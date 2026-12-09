package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/demo/internal/check"
)

func TestParseFlagsDefaults(t *testing.T) {
	c, err := parseFlags([]string{"-kind", "billing", "-expect", "clean"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Key != "42" || c.Initial != 1000 || c.CallTimeout != c.Pause+2*time.Minute {
		t.Fatalf("config = %+v", c)
	}
	c, err = parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Key != "sku-1" || c.Initial != 10 {
		t.Fatalf("inventory defaults = %+v", c)
	}
	for _, args := range [][]string{
		{"-kind", "orders"},
		{"-kind", "billing", "-key", "abc"},
		{"-expect", "sometimes"},
		{"-unknown"},
	} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("parseFlags(%v) accepted", args)
		}
	}
}

func TestTargets(t *testing.T) {
	d := driver{cfg: config{Kind: KindBilling, Key: "42", Amount: 100}}
	if got := d.target("http://b:8080", time.Minute); got != "http://b:8080/debit?account=42&amount=100&pause=1m0s" {
		t.Errorf("billing target = %s", got)
	}
	if b := d.baseline(); b.Accounts[42] != 0 || len(b.Accounts) != 1 {
		t.Errorf("billing baseline = %+v", b)
	}
	d.cfg = config{Kind: KindInventory, Key: "sku-1", Initial: 10}
	if got := d.target("http://a:8080", 0); got != "http://a:8080/reserve?pause=0s&sku=sku-1" {
		t.Errorf("inventory target = %s", got)
	}
	if b := d.baseline(); b.Inventory["sku-1"] != 10 {
		t.Errorf("inventory baseline = %+v", b)
	}
}

// fakeService records the pause each instance was asked for.
type fakeService struct {
	mu     sync.Mutex
	pauses []string
	status int
}

func (f *fakeService) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /reserve", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.pauses = append(f.pauses, r.URL.Query().Get("pause"))
		f.mu.Unlock()
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	return mux
}

func TestDriverRun(t *testing.T) {
	a := &fakeService{status: http.StatusOK}
	b := &fakeService{status: http.StatusOK}
	srvA := httptest.NewServer(a.handler())
	defer srvA.Close()
	srvB := httptest.NewServer(b.handler())
	defer srvB.Close()

	var resetWith check.Baseline
	d := driver{
		cfg: config{
			Kind: KindInventory, A: srvA.URL, B: srvB.URL, Key: "sku-1", Initial: 10,
			Pause: time.Minute, BDelay: time.Second, Expect: check.ExpectViolations, ReadyWait: time.Second,
		},
		client: srvA.Client(),
		reset: func(_ context.Context, b check.Baseline) error {
			resetWith = b
			return nil
		},
		load: func(context.Context) (check.State, error) {
			return check.State{Stock: []check.StockRow{{SKU: "sku-1", Initial: 10, Qty: 9, Reservations: 2}}}, nil
		},
		log:   io.Discard,
		sleep: func(context.Context, time.Duration) error { return nil },
	}
	out, err := d.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.Report.Violations != 1 {
		t.Fatalf("outcome = %+v", out)
	}
	if resetWith.Inventory["sku-1"] != 10 {
		t.Errorf("reset with %+v", resetWith)
	}
	if len(a.pauses) != 1 || a.pauses[0] != "1m0s" || len(b.pauses) != 1 || b.pauses[0] != "0s" {
		t.Errorf("pauses: a=%v b=%v", a.pauses, b.pauses)
	}
	if out.A.Status != http.StatusOK || !bytes.Contains(out.A.Body, []byte(`"ok"`)) {
		t.Errorf("call A = %+v", out.A)
	}

	d.cfg.Expect = check.ExpectClean
	out, err = d.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if out.OK {
		t.Error("clean expectation met with a violation")
	}
}

func TestDriverErrors(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	d := driver{
		cfg:    config{Kind: KindInventory, A: down.URL, B: down.URL, ReadyWait: 0},
		client: down.Client(),
		log:    io.Discard,
		sleep:  func(context.Context, time.Duration) error { return nil },
	}
	if _, err := d.run(context.Background()); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("run() = %v, want not ready", err)
	}

	up := &fakeService{status: http.StatusConflict}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	d.cfg.A, d.cfg.B = srv.URL, srv.URL
	d.client = srv.Client()
	d.reset = func(context.Context, check.Baseline) error { return errors.New("reset failed") }
	if _, err := d.run(context.Background()); err == nil || !strings.Contains(err.Error(), "reset failed") {
		t.Fatalf("run() = %v, want reset error", err)
	}

	d.reset = func(context.Context, check.Baseline) error { return nil }
	d.load = func(context.Context) (check.State, error) { return check.State{}, errors.New("load failed") }
	out, err := d.run(context.Background())
	if err == nil || out.A.Status != http.StatusConflict {
		t.Fatalf("run() = %+v, %v", out, err)
	}
}

func TestCallTransportError(t *testing.T) {
	d := driver{client: &http.Client{Timeout: time.Second}}
	c := d.call(context.Background(), "http://127.0.0.1:1/reserve")
	if c.Error == "" || c.Status != 0 {
		t.Fatalf("call = %+v", c)
	}
}

func TestRunUsage(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(context.Background(), []string{"-kind", "x"}, "postgres://x", io.Discard, &stderr); code != 2 {
		t.Fatalf("code = %d", code)
	}
	if code := run(context.Background(), nil, "", io.Discard, &stderr); code != 2 {
		t.Fatalf("code without DATABASE_URL = %d", code)
	}
}
