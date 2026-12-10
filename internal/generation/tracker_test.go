package generation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

type memStore struct {
	mu    sync.Mutex
	next  int64
	byID  map[string]int64
	calls atomic.Int64
	fail  error
}

func newMemStore() *memStore { return &memStore{next: 1, byID: map[string]int64{}} }

func (m *memStore) NextGeneration(_ context.Context, replid string) (int64, error) {
	m.calls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return 0, m.fail
	}
	if g, ok := m.byID[replid]; ok {
		return g, nil
	}
	g := m.next
	m.next++
	m.byID[replid] = g
	return g, nil
}

type sink struct {
	mu     sync.Mutex
	events []contracts.Event
}

func (s *sink) Emit(_ context.Context, ev contracts.Event) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	return nil
}

func TestFR11_TrackerMonotonic(t *testing.T) {
	store := newMemStore()
	reg := prometheus.NewRegistry()
	m, err := contracts.NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	sk := &sink{}
	tr := NewTracker(store, TrackerOptions{GatewayID: "gw-1", Journal: sk, Metrics: m})
	var changes []State
	tr.OnChange(func(s State) { changes = append(changes, s) })
	ctx := context.Background()

	if r, g := tr.Current(); r != "" || g != 0 {
		t.Fatalf("initial = %q %d", r, g)
	}
	if g, err := tr.Generation(ctx, "a"); err != nil || g != 1 {
		t.Fatalf("a = %d, %v", g, err)
	}
	if g, err := tr.Generation(ctx, "b"); err != nil || g != 2 {
		t.Fatalf("b = %d, %v", g, err)
	}
	// The old master comes back with its old replid: it keeps its old
	// generation and does not become current.
	if g, err := tr.Generation(ctx, "a"); err != nil || g != 1 {
		t.Fatalf("a again = %d, %v", g, err)
	}
	if st := tr.State(); st.Replid != "b" || st.Generation != 2 {
		t.Fatalf("state = %+v", st)
	}
	calls := store.calls.Load()
	for range 10 {
		_, _ = tr.Generation(ctx, "a")
		_, _ = tr.Generation(ctx, "b")
	}
	if store.calls.Load() != calls {
		t.Fatal("known replids reached the store")
	}
	if len(changes) != 2 || changes[1].Generation != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	if got := testutil.ToFloat64(m.Generation); got != 2 {
		t.Fatalf("gauge = %v", got)
	}
	if len(sk.events) != 2 || sk.events[1].Type != contracts.EventGenerationChanged || sk.events[1].Epoch.Generation != 2 ||
		sk.events[1].Details["previous_replid"] != "a" || sk.events[1].GatewayID != "gw-1" || sk.events[1].ID == "" {
		t.Fatalf("events = %+v", sk.events)
	}
}

func TestTrackerErrors(t *testing.T) {
	store := newMemStore()
	store.fail = errors.New("connection refused")
	tr := NewTracker(store, TrackerOptions{})
	if _, err := tr.Generation(context.Background(), "a"); err == nil {
		t.Fatal("store error swallowed")
	}
	if _, err := tr.Generation(context.Background(), ""); err == nil {
		t.Fatal("empty replid accepted")
	}
	if r, _ := tr.Current(); r != "" {
		t.Fatal("failed lookup became current")
	}
	store.fail = nil
	if g, err := tr.Generation(context.Background(), "a"); err != nil || g != 1 {
		t.Fatalf("after recovery = %d, %v", g, err)
	}
}

func TestTrackerConcurrentFailover(t *testing.T) {
	store := newMemStore()
	tr := NewTracker(store, TrackerOptions{})
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			if g, err := tr.Generation(context.Background(), "new-master"); err != nil || g != 1 {
				t.Errorf("generation = %d, %v", g, err)
			}
		})
	}
	wg.Wait()
	if n := store.calls.Load(); n != 1 {
		t.Fatalf("%d store calls for one replid", n)
	}
}

func TestTrackerRecentBounded(t *testing.T) {
	tr := NewTracker(newMemStore(), TrackerOptions{})
	for i := range 3 * recentLimit {
		if _, err := tr.Generation(context.Background(), string(rune('A'+i))); err != nil {
			t.Fatal(err)
		}
	}
	tr.mu.Lock()
	n := len(tr.recent)
	tr.mu.Unlock()
	if n > recentLimit {
		t.Fatalf("recent holds %d", n)
	}
}
