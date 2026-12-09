// Command scenario drives the stale-write scenario against two instances of a
// demo service and checks the result:
//
//  1. reset the key to a known value;
//  2. instance A takes the lock, reads, and pauses for longer than the lock
//     TTL;
//  3. instance B asks for the same lock shortly after, waits until A's lock
//     expires, takes it, reads and writes;
//  4. A wakes up and writes based on its old read;
//  5. the checker counts broken invariants.
//
// Without fencing, step 4 overwrites B and the checker reports violations.
// With fencing (manual tokens or the gateway) A's write is rejected.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/demo/internal/check"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv("DATABASE_URL"), os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// Kinds of demo services the scenario knows how to call.
const (
	KindInventory = "inventory"
	KindBilling   = "billing"
)

type config struct {
	Kind        string
	A, B        string
	Key         string
	Initial     int64
	Amount      int64
	Pause       time.Duration
	BDelay      time.Duration
	Expect      string
	ReadyWait   time.Duration
	CallTimeout time.Duration
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var c config
	fs := flag.NewFlagSet("scenario", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.Kind, "kind", KindInventory, "service kind: inventory or billing")
	fs.StringVar(&c.A, "a", "http://inventory-a:8080", "base URL of instance A (the one that stalls)")
	fs.StringVar(&c.B, "b", "http://inventory-b:8080", "base URL of instance B")
	fs.StringVar(&c.Key, "key", "", "SKU or account id (default sku-1 or 42)")
	fs.Int64Var(&c.Initial, "initial", 0, "initial qty or balance (default 10 or 1000)")
	fs.Int64Var(&c.Amount, "amount", 100, "debit amount for billing")
	fs.DurationVar(&c.Pause, "pause", 60*time.Second, "pause of instance A, longer than the lock TTL")
	fs.DurationVar(&c.BDelay, "b-delay", 2*time.Second, "delay before B asks for the lock")
	fs.StringVar(&c.Expect, "expect", check.ExpectAny, "exit 1 unless the result matches: any, violations or clean")
	fs.DurationVar(&c.ReadyWait, "ready-wait", time.Minute, "how long to wait for both instances to answer /healthz")
	fs.DurationVar(&c.CallTimeout, "call-timeout", 0, "timeout of one call (default pause + 2m)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	switch c.Kind {
	case KindInventory:
		c.Key = orDefault(c.Key, "sku-1")
		c.Initial = orDefaultInt(c.Initial, 10)
	case KindBilling:
		c.Key = orDefault(c.Key, "42")
		c.Initial = orDefaultInt(c.Initial, 1000)
		if _, err := strconv.ParseInt(c.Key, 10, 64); err != nil {
			return c, fmt.Errorf("billing key must be an account id: %w", err)
		}
	default:
		return c, fmt.Errorf("unknown kind %q", c.Kind)
	}
	if c.CallTimeout == 0 {
		c.CallTimeout = c.Pause + 2*time.Minute
	}
	return c, check.ValidateExpect(c.Expect)
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func orDefaultInt(v, def int64) int64 {
	if v == 0 {
		return def
	}
	return v
}

func run(ctx context.Context, args []string, dsn string, stdout, stderr io.Writer) int {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stderr, err)
		}
		return 2
	}
	if dsn == "" {
		_, _ = fmt.Fprintln(stderr, "DATABASE_URL is required")
		return 2
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "connect:", err)
		return 1
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	d := driver{
		cfg:    cfg,
		client: &http.Client{Timeout: cfg.CallTimeout},
		reset:  func(ctx context.Context, b check.Baseline) error { return check.Reset(ctx, conn, b) },
		load:   func(ctx context.Context) (check.State, error) { return check.Load(ctx, conn) },
		log:    stderr,
	}
	out, err := d.run(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	if !out.OK {
		_, _ = fmt.Fprintf(stderr, "expected %s, got %d violations\n", cfg.Expect, out.Report.Violations)
		return 1
	}
	return 0
}

// Call is the outcome of one request to a service instance.
type Call struct {
	URL       string          `json:"url"`
	Status    int             `json:"status"`
	ElapsedMS int64           `json:"elapsed_ms"`
	Body      json.RawMessage `json:"body,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// Outcome is printed as JSON at the end of a run.
type Outcome struct {
	Scenario string       `json:"scenario"`
	Kind     string       `json:"kind"`
	Key      string       `json:"key"`
	Initial  int64        `json:"initial"`
	Pause    string       `json:"pause"`
	A        Call         `json:"a"`
	B        Call         `json:"b"`
	Report   check.Report `json:"report"`
	Expect   string       `json:"expect"`
	OK       bool         `json:"ok"`
}

type driver struct {
	cfg    config
	client *http.Client
	reset  func(context.Context, check.Baseline) error
	load   func(context.Context) (check.State, error)
	log    io.Writer
	sleep  func(context.Context, time.Duration) error
}

func (d *driver) run(ctx context.Context) (Outcome, error) {
	cfg := d.cfg
	out := Outcome{Scenario: "stale-write", Kind: cfg.Kind, Key: cfg.Key, Initial: cfg.Initial, Pause: cfg.Pause.String(), Expect: cfg.Expect}
	if d.sleep == nil {
		d.sleep = sleep
	}
	for _, base := range []string{cfg.A, cfg.B} {
		if err := d.waitReady(ctx, base); err != nil {
			return out, err
		}
	}
	if err := d.reset(ctx, d.baseline()); err != nil {
		return out, err
	}

	var wg sync.WaitGroup
	wg.Go(func() { out.A = d.call(ctx, d.target(cfg.A, cfg.Pause)) })
	if err := d.sleep(ctx, cfg.BDelay); err != nil {
		wg.Wait()
		return out, err
	}
	_, _ = fmt.Fprintf(d.log, "A paused for %s; B asks for the same lock\n", cfg.Pause)
	out.B = d.call(ctx, d.target(cfg.B, 0))
	_, _ = fmt.Fprintf(d.log, "B finished with %d; waiting for A\n", out.B.Status)
	wg.Wait()

	state, err := d.load(ctx)
	if err != nil {
		return out, err
	}
	out.Report = check.Evaluate(state)
	out.OK = check.Meets(out.Report, cfg.Expect)
	return out, nil
}

func (d *driver) baseline() check.Baseline {
	if d.cfg.Kind == KindBilling {
		id, _ := strconv.ParseInt(d.cfg.Key, 10, 64)
		return check.Baseline{Accounts: map[int64]int64{id: d.cfg.Initial}}
	}
	return check.Baseline{Inventory: map[string]int64{d.cfg.Key: d.cfg.Initial}}
}

func (d *driver) target(base string, pause time.Duration) string {
	q := url.Values{}
	q.Set("pause", pause.String())
	if d.cfg.Kind == KindBilling {
		q.Set("account", d.cfg.Key)
		q.Set("amount", strconv.FormatInt(d.cfg.Amount, 10))
		return base + "/debit?" + q.Encode()
	}
	q.Set("sku", d.cfg.Key)
	return base + "/reserve?" + q.Encode()
}

func (d *driver) call(ctx context.Context, target string) Call {
	c := Call{URL: target}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, http.NoBody)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	resp, err := d.client.Do(req)
	if err != nil {
		c.Error = err.Error()
		c.ElapsedMS = time.Since(start).Milliseconds()
		return c
	}
	defer resp.Body.Close() //nolint:errcheck // read fully below
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	c.Status = resp.StatusCode
	if err != nil {
		c.Error = err.Error()
	}
	if json.Valid(body) {
		c.Body = body
	} else if len(body) > 0 {
		c.Error = string(body)
	}
	c.ElapsedMS = time.Since(start).Milliseconds()
	return c
}

func (d *driver) waitReady(ctx context.Context, base string) error {
	deadline := time.Now().Add(d.cfg.ReadyWait)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", http.NoBody)
		if err != nil {
			return fmt.Errorf("health of %s: %w", base, err)
		}
		resp, err := d.client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is not ready: %w", base, err)
		}
		if err := d.sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("interrupted: %w", ctx.Err())
	}
}
