// Command demo shows the stale write scenario on the compose stand twice:
// two redsync instances talking to Redis and PostgreSQL directly, and the
// same two instances, same image, each behind a sidecar gateway in protect
// or observe mode. It prints what happened to the late write of the stalled instance
// and what the checker found. Run it with make demo.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/test/e2e/stand"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

type options struct {
	project string
	ttl     time.Duration
	pause   time.Duration
	mode    contracts.Mode
	down    bool
	verbose bool
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.project, "project", "rubicon", "compose project name")
	fs.DurationVar(&o.ttl, "ttl", 41*time.Second, "lock TTL of the demo services")
	fs.DurationVar(&o.pause, "pause", 60*time.Second, "pause of instance A, longer than the TTL")
	mode := fs.String("mode", string(contracts.ModeProtect), "mode of the lock mappings: protect or observe")
	fs.BoolVar(&o.down, "down", false, "remove the stand afterwards")
	fs.BoolVar(&o.verbose, "v", false, "print docker commands")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	o.mode = contracts.Mode(*mode)
	if o.mode != contracts.ModeProtect && o.mode != contracts.ModeObserve {
		return o, fmt.Errorf("unknown mode %q", *mode)
	}
	if o.pause <= o.ttl {
		return o, fmt.Errorf("pause %s must be longer than the TTL %s", o.pause, o.ttl)
	}
	return o, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parse(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	var log io.Writer
	if o.verbose {
		log = stderr
	}
	s, err := stand.New(stand.Options{Project: o.project, LockTTL: o.ttl, LockWait: o.ttl + 30*time.Second, Log: log})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if o.down {
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
			if err := s.Down(ctx); err != nil {
				_, _ = fmt.Fprintln(stderr, "stand down:", err)
			}
		}()
	}
	r, err := demo(ctx, s, o, stdout)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	report(stdout, o, r)
	if !o.down {
		_, _ = fmt.Fprintf(stdout, "\nThe stand keeps running. Remove it with:\n  docker compose -f %s -p %s --profile base --profile gateway down -v\n", s.File, s.Project)
	}
	if !r.ok(o.mode) {
		return 1
	}
	return 0
}

type result struct {
	baseline  stand.Outcome
	protected stand.Outcome
	violation *stand.ViolationRow
}

func (r result) ok(mode contracts.Mode) bool {
	if r.baseline.Report.Violations == 0 || r.violation == nil {
		return false
	}
	if mode == contracts.ModeObserve {
		return r.protected.A.Status == http.StatusOK
	}
	return r.protected.Report.Violations == 0 && r.protected.A.Status == http.StatusConflict
}

func step(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, "%s  "+format+"\n", append([]any{time.Now().Format("15:04:05")}, args...)...)
}

func demo(ctx context.Context, s *stand.Stand, o options, w io.Writer) (result, error) {
	var r result
	step(w, "starting the stand (the first run builds the images, it takes several minutes)")
	err := s.Up(ctx, []string{stand.ProfileBase, stand.ProfileGateway},
		"inventory-a", "inventory-b", "inventory-gw-a", "inventory-gw-b")
	if err != nil {
		return r, err
	}
	// The baseline instances write without the gateway; protection
	// triggers left from an earlier run would refuse that.
	if err := s.Unprotect(ctx); err != nil {
		return r, err
	}
	step(w, "without Rubicon: A takes lock:sku:sku-1 and stalls for %s, its lease is %s", o.pause, o.ttl)
	r.baseline, err = s.Scenario(ctx, stand.KindInventory, "http://inventory-a:8080", "http://inventory-b:8080", o.pause, "any")
	if err != nil {
		return r, err
	}

	step(w, "publishing the lock mappings in %s mode", o.mode)
	if err := s.Protect(ctx, o.mode); err != nil {
		return r, err
	}

	step(w, "with Rubicon: the same images, each instance behind its sidecar gateway")
	last, err := s.LastViolationID(ctx)
	if err != nil {
		return r, err
	}
	r.protected, err = s.Scenario(ctx, stand.KindInventory, "http://pod-inventory-a:8080", "http://pod-inventory-b:8080", o.pause, "any")
	if err != nil {
		return r, err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := s.Violations(ctx, last)
		if err != nil {
			return r, err
		}
		if len(rows) > 0 {
			r.violation = &rows[0]
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	return r, nil
}

func report(w io.Writer, o options, r result) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	p("")
	p("Stale write after a pause: lease %s, A stalls for %s", o.ttl, o.pause)
	p("")
	p("Without Rubicon (redsync, direct to Redis and PostgreSQL)")
	p("  B's write:        %s", describe(r.baseline.B))
	p("  A's late write:   %s", describe(r.baseline.A))
	p("  checker:          %d violations%s", r.baseline.Report.Violations, invariants(r.baseline.Report))
	p("")
	p("With Rubicon (%s mode, sidecar gateway)", o.mode)
	p("  B's write:        %s", describe(r.protected.B))
	p("  A's late write:   %s", describe(r.protected.A))
	p("  checker:          %d violations%s", r.protected.Report.Violations, invariants(r.protected.Report))
	if v := r.violation; v != nil {
		p("  fence_violation:  #%d %s at %s, client %s, lock %s", v.ID, v.Reason, v.Stage, v.ClientID, v.LockKey)
	}
	p("")
	switch {
	case !r.ok(o.mode):
		p("Result: the demo did not go as expected, see above.")
	case o.mode == contracts.ModeObserve:
		p("Result: observe mode let A's write through and put it on record.")
	default:
		p("Result: without Rubicon %d violations; with Rubicon 0, A's write rejected.", r.baseline.Report.Violations)
	}
}

func describe(c stand.Call) string {
	switch c.Status {
	case http.StatusOK:
		return "accepted (HTTP 200)"
	case 0:
		return "no answer: " + c.Error
	default:
		msg := c.Message()
		if i := strings.Index(msg, contracts.ErrorMessagePrefix); i >= 0 {
			msg = msg[i:]
		}
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return fmt.Sprintf("rejected (HTTP %d): %s", c.Status, msg)
	}
}

func invariants(r stand.Report) string {
	if len(r.ByInvariant) == 0 {
		return ""
	}
	names := make([]string, 0, len(r.ByInvariant))
	for k, v := range r.ByInvariant {
		if v > 0 {
			names = append(names, fmt.Sprintf("%s=%d", k, v))
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return " (" + strings.Join(names, ", ") + ")"
}
