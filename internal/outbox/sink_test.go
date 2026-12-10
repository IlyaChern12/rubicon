package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// fakeExecer records fence.append_events calls; fail makes the next calls
// fail, block holds them until released.
type fakeExecer struct {
	mu    sync.Mutex
	calls [][]appendEvent
	fail  int
	block chan struct{}
}

func (f *fakeExecer) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return pgconn.CommandTag{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if sql != AppendEventsQuery {
		return pgconn.CommandTag{}, errors.New("unexpected query " + sql)
	}
	if f.fail > 0 {
		f.fail--
		return pgconn.CommandTag{}, errors.New("connection refused")
	}
	payload, ok := args[0].(string)
	if !ok {
		return pgconn.CommandTag{}, errors.New("payload is not a string")
	}
	var evs []appendEvent
	if err := json.Unmarshal([]byte(payload), &evs); err != nil {
		return pgconn.CommandTag{}, err
	}
	f.calls = append(f.calls, evs)
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (f *fakeExecer) events() []appendEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []appendEvent
	for _, c := range f.calls {
		out = append(out, c...)
	}
	return out
}

func (f *fakeExecer) batches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func acquired(i int) contracts.Event {
	return contracts.Event{
		Type: contracts.EventLockAcquired, GatewayID: "gw-1", ClientID: "pod-a",
		LockKey: "lock:account:1", Epoch: contracts.Epoch{Generation: 2, Counter: int64(i + 1)},
		Details: map[string]any{"ttl_ms": 30000},
	}
}

func runSink(t *testing.T, s *Sink) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func TestSinkWritesBatches(t *testing.T) {
	db := &fakeExecer{}
	s, err := NewSink(db, SinkConfig{BatchSize: 10, FlushInterval: time.Hour}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	stop := runSink(t, s)
	for i := range 25 {
		if err := s.Emit(context.Background(), acquired(i)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for db.batches() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if db.batches() != 2 {
		t.Fatalf("%d full batches written before shutdown, want 2", db.batches())
	}
	// The last 5 go out on shutdown.
	stop()
	evs := db.events()
	if len(evs) != 25 {
		t.Fatalf("%d events written, want 25", len(evs))
	}
	first := evs[0]
	if first.ID == "" || first.TS == "" || first.Epoch != "2:1" || first.GatewayID != "gw-1" || first.Details["ttl_ms"] != float64(30000) {
		t.Fatalf("first event %+v", first)
	}
	if v := testutil.ToFloat64(s.written); v != 25 {
		t.Fatalf("written = %v", v)
	}
}

func TestSinkFlushInterval(t *testing.T) {
	db := &fakeExecer{}
	s, _ := NewSink(db, SinkConfig{FlushInterval: 10 * time.Millisecond}, nil, nil)
	stop := runSink(t, s)
	defer stop()
	ev := acquired(0)
	ev.Epoch = contracts.Epoch{}
	_ = s.Emit(context.Background(), ev)
	deadline := time.Now().Add(2 * time.Second)
	for len(db.events()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	evs := db.events()
	if len(evs) != 1 || evs[0].Epoch != "" {
		t.Fatalf("events %+v", evs)
	}
}

func TestSinkSkipsAndRejects(t *testing.T) {
	db := &fakeExecer{}
	s, _ := NewSink(db, SinkConfig{QueueSize: 4}, nil, nil)
	for _, typ := range []contracts.EventType{contracts.EventTxnEntered, contracts.EventWriteRejected, contracts.EventPrecommitRollback} {
		if err := s.Emit(context.Background(), contracts.Event{Type: typ, GatewayID: "gw"}); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
	if len(s.queue) != 0 {
		t.Fatal("events recorded by PostgreSQL must be skipped")
	}
	if err := s.Emit(context.Background(), contracts.Event{Type: "lock_stolen", GatewayID: "gw"}); err == nil {
		t.Fatal("unknown type accepted")
	}
	if err := s.Emit(context.Background(), contracts.Event{Type: contracts.EventFailClosed}); err == nil {
		t.Fatal("event without gateway accepted")
	}
}

func TestSinkDropsWhenQueueFull(t *testing.T) {
	reg := prometheus.NewRegistry()
	s, err := NewSink(&fakeExecer{}, SinkConfig{QueueSize: 3}, nil, reg)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := s.Emit(context.Background(), acquired(i)); err != nil {
			t.Fatal(err)
		}
	}
	if v := testutil.ToFloat64(s.dropped.WithLabelValues(DropQueueFull)); v != 2 {
		t.Fatalf("dropped = %v, want 2", v)
	}
	if n, _ := testutil.GatherAndCount(reg, MetricJournalDroppedTotal); n != 2 {
		t.Fatalf("dropped series = %d", n)
	}
	if _, err := NewSink(&fakeExecer{}, SinkConfig{}, nil, reg); err == nil {
		t.Fatal("second registration must fail")
	}
}

func TestSinkRetriesThenDrops(t *testing.T) {
	db := &fakeExecer{fail: 2}
	s, _ := NewSink(db, SinkConfig{BatchSize: 2, FlushInterval: time.Hour, Attempts: 3}, nil, nil)
	stop := runSink(t, s)
	_ = s.Emit(context.Background(), acquired(0))
	_ = s.Emit(context.Background(), acquired(1))
	deadline := time.Now().Add(3 * time.Second)
	for len(db.events()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(db.events()) != 2 {
		t.Fatal("batch not written after two failures")
	}

	db.mu.Lock()
	db.fail = 10
	db.mu.Unlock()
	_ = s.Emit(context.Background(), acquired(2))
	_ = s.Emit(context.Background(), acquired(3))
	deadline = time.Now().Add(3 * time.Second)
	for testutil.ToFloat64(s.dropped.WithLabelValues(DropWriteFailed)) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stop()
	if v := testutil.ToFloat64(s.dropped.WithLabelValues(DropWriteFailed)); v != 2 {
		t.Fatalf("dropped after failures = %v, want 2", v)
	}
}

// On shutdown with the database hanging, leftovers are dropped after
// WriteTimeout instead of holding the gateway.
func TestSinkShutdownBounded(t *testing.T) {
	db := &fakeExecer{block: make(chan struct{})}
	s, _ := NewSink(db, SinkConfig{WriteTimeout: 50 * time.Millisecond, FlushInterval: time.Hour}, nil, nil)
	stop := runSink(t, s)
	for i := range 3 {
		_ = s.Emit(context.Background(), acquired(i))
	}
	time.Sleep(10 * time.Millisecond)
	start := time.Now()
	stop()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("shutdown took %s", d)
	}
	if v := testutil.ToFloat64(s.dropped.WithLabelValues(DropWriteFailed)); v != 3 {
		t.Fatalf("dropped = %v, want 3", v)
	}
}

func TestSinkConfig(t *testing.T) {
	if _, err := NewSink(&fakeExecer{}, SinkConfig{BatchSize: 1001}, nil, nil); err == nil {
		t.Fatal("batch above the SQL limit accepted")
	}
	for _, typ := range contracts.EventTypes() {
		want := typ != contracts.EventTxnEntered && typ != contracts.EventWriteAccepted &&
			typ != contracts.EventWriteRejected && typ != contracts.EventWriteWithoutEpoch &&
			typ != contracts.EventPrecommitRollback
		if GatewayEvent(typ) != want {
			t.Errorf("GatewayEvent(%s) = %v", typ, !want)
		}
	}
}
