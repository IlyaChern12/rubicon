package pgproxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func ctxShort(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

type fakeSink struct {
	mu     sync.Mutex
	events []contracts.Event
}

func (f *fakeSink) Emit(_ context.Context, ev contracts.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	return nil
}

func (f *fakeSink) types() []contracts.EventType {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]contracts.EventType, 0, len(f.events))
	for i := range f.events {
		out = append(out, f.events[i].Type)
	}
	return out
}

type fakeStore struct {
	err error
	got chan Violation
}

func (f *fakeStore) StoreViolation(_ context.Context, v Violation) error {
	f.got <- v
	return f.err
}

func TestViolationRecorder(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := contracts.NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{got: make(chan Violation, 4)}
	sink := &fakeSink{}
	r := NewViolationRecorder(RecorderOptions{Store: store, Sink: sink, Metrics: m, QueueSize: 1, Workers: 1})
	v, ok := violationFromError("40001", "rubicon: fencing violation", `{"reason":"stale_epoch","mode":"protect","lock_key":"k","epoch":"1:2","table":"public.accounts"}`)
	if !ok {
		t.Fatal("violation not recognized")
	}
	if !r.Submit(v) {
		t.Fatal("submit failed")
	}
	got := <-store.got
	if got.Field("lock_key") != "k" {
		t.Errorf("stored %+v", got)
	}
	r.Close()
	if r.Stored() != 1 {
		t.Errorf("stored = %d", r.Stored())
	}
	if n := testutil.ToFloat64(m.FenceViolations.WithLabelValues("protect", "stale_epoch")); n != 1 {
		t.Errorf("metric = %v", n)
	}
	evs := sink.types()
	if len(evs) != 1 || evs[0] != contracts.EventWriteRejected {
		t.Errorf("events %v", evs)
	}
	if r.Submit(v) || r.Dropped() != 1 {
		t.Error("submit after close must drop")
	}

	if _, ok := violationFromError("40001", "could not serialize access", ""); ok {
		t.Error("plain serialization failure treated as fence violation")
	}
	if _, ok := violationFromError("23505", "rubicon: x", ""); ok {
		t.Error("other code treated as fence violation")
	}
	nonJSON, ok := violationFromError("40001", "rubicon: x", "not json")
	if !ok || nonJSON.Detail != nil || nonJSON.RawDetail != "not json" {
		t.Errorf("non-JSON detail: %+v", nonJSON)
	}
	if boundedReason("free text") != "unknown" || boundedReason(contracts.ReasonMissingVia) != contracts.ReasonMissingVia {
		t.Error("boundedReason")
	}

	failing := &fakeStore{err: errors.New("db down"), got: make(chan Violation, 8)}
	r2 := NewViolationRecorder(RecorderOptions{Store: failing})
	r2.Submit(nonJSON)
	<-failing.got
	r2.Close()
	if r2.Dropped() != 1 {
		t.Errorf("failed write not counted: %d", r2.Dropped())
	}

	blocked := &fakeStore{got: make(chan Violation)}
	r3 := NewViolationRecorder(RecorderOptions{Store: blocked, QueueSize: 1, Workers: 1})
	r3.Submit(v) // taken by the worker, which blocks in the store
	deadline := time.Now().Add(2 * time.Second)
	for len(r3.queue) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	r3.Submit(v) // fills the queue
	if r3.Submit(v) {
		t.Error("submit to a full queue succeeded")
	}
	go func() {
		for range blocked.got {
		}
	}()
	r3.Close()
	close(blocked.got)
}

func TestPGConnectorErrors(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b := make([]byte, 16)
		n, _ := io.ReadFull(c, b)
		got <- b[:n]
		_ = c.Close()
	}()
	pc := &PGConnector{Addr: ln.Addr().String(), Credentials: StaticCredentials{"app": "pw"}, DialTimeout: time.Second}
	ctx := ctxShort(t)
	if err := pc.Cancel(ctx, 7, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	b := <-got
	if len(b) != 16 || binary.BigEndian.Uint32(b[4:]) != 80877102 || binary.BigEndian.Uint32(b[8:]) != 7 {
		t.Errorf("cancel packet %x", b)
	}
	_ = ln.Close()

	if _, err := pc.Connect(ctx, "nobody", "db", nil); !errors.Is(err, ErrNoBackendPassword) {
		t.Errorf("unknown role: %v", err)
	}
	if _, err := (&PGConnector{Addr: "no-port", Credentials: pc.Credentials}).Connect(ctx, "app", "db", nil); err == nil {
		t.Error("bad address accepted")
	}
	if _, err := pc.Connect(ctx, "app", "db", map[string]string{"application_name": "x"}); err == nil {
		t.Error("connect to a closed port succeeded")
	}
	if err := pc.Cancel(ctx, 1, []byte{1, 2, 3, 4}); err == nil {
		t.Error("cancel to a closed port succeeded")
	}
}
