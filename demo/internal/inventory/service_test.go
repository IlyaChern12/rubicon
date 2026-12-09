package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/demo/internal/pause"
)

type fakeLease struct {
	token    int64
	held     bool
	released bool
}

func (l *fakeLease) Token() int64 { return l.token }

func (l *fakeLease) Release(context.Context) (bool, error) {
	l.released = true
	return l.held, nil
}

type fakeLocker struct {
	lease *fakeLease
	err   error
	keys  []string
}

func (f *fakeLocker) Acquire(_ context.Context, key string) (Lease, error) {
	f.keys = append(f.keys, key)
	if f.err != nil {
		return nil, f.err
	}
	return f.lease, nil
}

type fakeStock struct {
	mu       sync.Mutex
	qty      map[string]int64
	readErr  error
	writeErr error
	writes   []string
	tokens   []int64
}

func (f *fakeStock) ReadQty(_ context.Context, sku string) (int64, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}
	q, ok := f.qty[sku]
	if !ok {
		return 0, ErrUnknownSKU
	}
	return q, nil
}

func (f *fakeStock) Write(_ context.Context, sku string, before, token int64, instance string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	f.qty[sku] = before - 1
	f.writes = append(f.writes, instance)
	f.tokens = append(f.tokens, token)
	return nil
}

type sleepRecorder struct{ slept []time.Duration }

func (s *sleepRecorder) sleep(_ context.Context, d time.Duration) error {
	s.slept = append(s.slept, d)
	return nil
}

func newService(t *testing.T, locker Locker, stock Stock, sampler *pause.Sampler, rec *sleepRecorder) *Service {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	p := NewPauser(sampler, log, rec.sleep)
	// A fake clock that advances by the slept amount keeps duration_ms exact.
	var now time.Time
	p.now = func() time.Time {
		var total time.Duration
		for _, d := range rec.slept {
			total += d
		}
		return now.Add(total)
	}
	return &Service{Instance: "inv-a", Locker: locker, Stock: stock, Pauser: p, Log: log, ReleaseTimeout: time.Second}
}

func TestReserveHappyPath(t *testing.T) {
	lease := &fakeLease{token: 9, held: true}
	locker := &fakeLocker{lease: lease}
	stock := &fakeStock{qty: map[string]int64{"sku-1": 10}}
	rec := &sleepRecorder{}
	sampler, _ := pause.NewSampler(pause.Config{Dist: pause.DistFixed, Fixed: 2 * time.Second, Probability: 1})
	svc := newService(t, locker, stock, sampler, rec)

	res, err := svc.Reserve(context.Background(), "sku-1", nil)
	if err != nil {
		t.Fatalf("Reserve() = %v", err)
	}
	want := Result{
		Instance: "inv-a", SKU: "sku-1", LockKey: "lock:sku:sku-1",
		QtyBefore: 10, QtyAfter: 9, PausedMS: 2000, Token: 9, LockHeld: true,
	}
	if res != want {
		t.Fatalf("Reserve() = %+v, want %+v", res, want)
	}
	if !lease.released {
		t.Error("lease not released")
	}
	if len(rec.slept) != 1 || rec.slept[0] != 2*time.Second {
		t.Errorf("slept %v, want [2s]", rec.slept)
	}
	if stock.tokens[0] != 9 {
		t.Errorf("write token = %d, want 9", stock.tokens[0])
	}
}

func TestReserveOverridePause(t *testing.T) {
	lease := &fakeLease{held: false}
	stock := &fakeStock{qty: map[string]int64{"sku-1": 3}}
	rec := &sleepRecorder{}
	sampler, _ := pause.NewSampler(pause.Config{Dist: pause.DistFixed, Fixed: time.Hour, Probability: 1})
	svc := newService(t, &fakeLocker{lease: lease}, stock, sampler, rec)

	zero := time.Duration(0)
	res, err := svc.Reserve(context.Background(), "sku-1", &zero)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.slept) != 0 {
		t.Fatalf("override 0 still slept %v", rec.slept)
	}
	if res.LockHeld {
		t.Error("LockHeld = true for an expired lease")
	}

	minute := time.Minute
	if _, err := svc.Reserve(context.Background(), "sku-1", &minute); err != nil {
		t.Fatal(err)
	}
	if len(rec.slept) != 1 || rec.slept[0] != time.Minute {
		t.Fatalf("slept %v, want [1m]", rec.slept)
	}
}

func TestReserveFailures(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		locker   *fakeLocker
		stock    *fakeStock
		wantErr  error
		released bool
	}{
		{
			name:    "lock timeout",
			locker:  &fakeLocker{err: ErrNotAcquired},
			stock:   &fakeStock{qty: map[string]int64{"s": 1}},
			wantErr: ErrNotAcquired,
		},
		{
			name:     "out of stock",
			locker:   &fakeLocker{lease: &fakeLease{held: true}},
			stock:    &fakeStock{qty: map[string]int64{"s": 0}},
			wantErr:  ErrOutOfStock,
			released: true,
		},
		{
			name:     "unknown sku",
			locker:   &fakeLocker{lease: &fakeLease{held: true}},
			stock:    &fakeStock{qty: map[string]int64{}},
			wantErr:  ErrUnknownSKU,
			released: true,
		},
		{
			name:     "write rejected",
			locker:   &fakeLocker{lease: &fakeLease{held: true}},
			stock:    &fakeStock{qty: map[string]int64{"s": 5}, writeErr: ErrWriteRejected},
			wantErr:  ErrWriteRejected,
			released: true,
		},
		{
			name:     "read error",
			locker:   &fakeLocker{lease: &fakeLease{held: true}},
			stock:    &fakeStock{qty: map[string]int64{"s": 5}, readErr: boom},
			wantErr:  boom,
			released: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newService(t, tt.locker, tt.stock, nil, &sleepRecorder{})
			_, err := svc.Reserve(context.Background(), "s", nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Reserve() = %v, want %v", err, tt.wantErr)
			}
			if tt.locker.lease != nil && tt.locker.lease.released != tt.released {
				t.Errorf("released = %v, want %v", tt.locker.lease.released, tt.released)
			}
		})
	}
}

func TestSleepHonoursContext(t *testing.T) {
	if err := Sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("Sleep() = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sleep() on canceled ctx = %v", err)
	}
}

func TestHandler(t *testing.T) {
	stock := &fakeStock{qty: map[string]int64{"sku-1": 2, "empty": 0}}
	svc := newService(t, &fakeLocker{lease: &fakeLease{held: true}}, stock, nil, &sleepRecorder{})
	failing := func(context.Context) error { return errors.New("db down") }
	h := Handler(svc, time.Minute, func(context.Context) error { return nil })
	hDown := Handler(svc, time.Minute, failing)

	tests := []struct {
		name     string
		h        http.Handler
		method   string
		target   string
		status   int
		wantBody string
	}{
		{name: "health", h: h, method: http.MethodGet, target: "/healthz", status: http.StatusOK, wantBody: `"ok"`},
		{name: "ready", h: h, method: http.MethodGet, target: "/readyz", status: http.StatusOK, wantBody: `"ready"`},
		{name: "not ready", h: hDown, method: http.MethodGet, target: "/readyz", status: http.StatusServiceUnavailable, wantBody: "db down"},
		{name: "reserve", h: h, method: http.MethodPost, target: "/reserve?sku=sku-1&pause=0s", status: http.StatusOK, wantBody: `"qty_after":1`},
		{name: "out of stock", h: h, method: http.MethodPost, target: "/reserve?sku=empty", status: http.StatusConflict, wantBody: CodeOutOfStock},
		{name: "unknown", h: h, method: http.MethodPost, target: "/reserve?sku=nope", status: http.StatusNotFound, wantBody: CodeUnknownSKU},
		{name: "bad sku", h: h, method: http.MethodPost, target: "/reserve?sku=a%20b", status: http.StatusBadRequest, wantBody: "bad_request"},
		{name: "bad pause", h: h, method: http.MethodPost, target: "/reserve?sku=sku-1&pause=-1s", status: http.StatusBadRequest, wantBody: "pause"},
		{name: "wrong method", h: h, method: http.MethodGet, target: "/reserve?sku=sku-1", status: http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tt.h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), tt.method, tt.target, http.NoBody))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.status, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("body %s does not contain %s", rec.Body, tt.wantBody)
			}
		})
	}
}

func TestClassifyHTTP(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{err: ErrWriteRejected, status: http.StatusConflict, code: CodeWriteRejected},
		{err: ErrStaleToken, status: http.StatusConflict, code: CodeStaleToken},
		{err: ErrNotAcquired, status: http.StatusServiceUnavailable, code: CodeLockTimeout},
		{err: errors.New("x"), status: http.StatusInternalServerError, code: CodeInternal},
	}
	for _, tt := range tests {
		status, code := classifyHTTP(tt.err)
		if status != tt.status || code != tt.code {
			t.Errorf("classifyHTTP(%v) = %d %s, want %d %s", tt.err, status, code, tt.status, tt.code)
		}
	}
}

func TestFailureBodyKeepsResult(t *testing.T) {
	stock := &fakeStock{qty: map[string]int64{"s": 4}, writeErr: ErrWriteRejected}
	svc := newService(t, &fakeLocker{lease: &fakeLease{held: false, token: 3}}, stock, nil, &sleepRecorder{})
	rec := httptest.NewRecorder()
	Handler(svc, time.Minute).ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/reserve?sku=s", http.NoBody))
	var f Failure
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.Code != CodeWriteRejected || f.Result.QtyBefore != 4 || f.Result.Token != 3 || f.Result.LockHeld {
		t.Fatalf("failure = %+v", f)
	}
}
