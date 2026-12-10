package telemetry

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

type insertCall struct {
	gateway  string
	patterns []string
	starts   []time.Time
	windows  []int32
	counts   []int64
	maxes    []int64
	data     [][]byte
}

type fakeStore struct {
	mu    sync.Mutex
	fail  error
	calls []insertCall
}

func (f *fakeStore) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return pgconn.CommandTag{}, f.fail
	}
	if sql != InsertHoldHistograms || len(args) != 7 {
		return pgconn.CommandTag{}, fmt.Errorf("unexpected statement with %d args", len(args))
	}
	var c insertCall
	var ok [7]bool
	c.gateway, ok[0] = args[0].(string)
	c.patterns, ok[1] = args[1].([]string)
	c.starts, ok[2] = args[2].([]time.Time)
	c.windows, ok[3] = args[3].([]int32)
	c.counts, ok[4] = args[4].([]int64)
	c.maxes, ok[5] = args[5].([]int64)
	c.data, ok[6] = args[6].([][]byte)
	for i, good := range ok {
		if !good {
			return pgconn.CommandTag{}, fmt.Errorf("argument %d has type %T", i+1, args[i])
		}
	}
	f.calls = append(f.calls, c)
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (f *fakeStore) last(t *testing.T) insertCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("nothing written")
	}
	return f.calls[len(f.calls)-1]
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestAggregator(t *testing.T, cfg AggregatorConfig) (*HoldAggregator, *fakeStore, *clock, *contracts.Metrics) {
	t.Helper()
	m, err := contracts.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	st := &fakeStore{}
	clk := &clock{t: time.Date(2026, 12, 9, 10, 0, 0, 123456789, time.UTC)}
	if cfg.GatewayID == "" {
		cfg.GatewayID = "gw-1"
	}
	a, err := NewHoldAggregator(cfg, AggregatorDeps{Store: st, Metric: m.LockHold, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Patterns().SetMappings(mappings("lock:account:{id}")); err != nil {
		t.Fatal(err)
	}
	return a, st, clk, m
}

func TestNewHoldAggregatorValidates(t *testing.T) {
	if _, err := NewHoldAggregator(AggregatorConfig{GatewayID: "gw"}, AggregatorDeps{}); err == nil {
		t.Fatal("accepted a nil store")
	}
	if _, err := NewHoldAggregator(AggregatorConfig{}, AggregatorDeps{Store: &fakeStore{}}); err == nil {
		t.Fatal("accepted an empty gateway id")
	}
	if _, err := NewHoldAggregator(AggregatorConfig{GatewayID: "gw", Layout: Layout{MinUS: 1, SubBuckets: 64, Octaves: 2}},
		AggregatorDeps{Store: &fakeStore{}}); err == nil {
		t.Fatal("accepted an invalid layout")
	}
}

func TestAggregatorFlushWritesWindowPerPattern(t *testing.T) {
	a, st, clk, m := newTestAggregator(t, AggregatorConfig{})
	start := clk.now()
	a.ObserveHold("lock:account:1", 40*time.Millisecond)
	a.ObserveHold("lock:account:2", 60*time.Millisecond)
	a.ObserveHold("lock:sku:9", 2*time.Second)
	a.ObserveHold("lock:sku:9", -time.Second) // clock went back: ignored
	clk.advance(10 * time.Second)

	if err := a.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := st.last(t)
	if c.gateway != "gw-1" || len(c.patterns) != 2 {
		t.Fatalf("call %+v", c)
	}
	byPattern := map[string]int{}
	for i, p := range c.patterns {
		byPattern[p] = i
		if !c.starts[i].Equal(start.Truncate(time.Microsecond)) || c.windows[i] != 10000 {
			t.Errorf("%s: start %s window %d", p, c.starts[i], c.windows[i])
		}
	}
	acc, sku := byPattern["lock:account:{id}"], byPattern["lock:*"]
	if c.counts[acc] != 2 || c.maxes[acc] != 60 || c.counts[sku] != 1 || c.maxes[sku] != 2000 {
		t.Fatalf("counts %v maxes %v", c.counts, c.maxes)
	}
	h, err := DecodeHistogram(c.data[acc])
	if err != nil || h.Count() != 2 {
		t.Fatalf("decoded %v, %v", h, err)
	}

	// The metric uses the same bounded labels.
	if n := testutil.CollectAndCount(m.LockHold, contracts.MetricLockHoldSeconds); n != 2 {
		t.Fatalf("%d series of %s", n, contracts.MetricLockHoldSeconds)
	}
	var dm dto.Metric
	pm, ok := m.LockHold.WithLabelValues("lock:account:{id}").(prometheus.Metric)
	if !ok {
		t.Fatal("observer is not a metric")
	}
	if err := pm.Write(&dm); err != nil {
		t.Fatal(err)
	}
	if got := dm.GetHistogram().GetSampleCount(); got != 2 {
		t.Fatalf("sample count %d", got)
	}

	// The next window starts where this one ended and is empty: nothing
	// is written for it.
	clk.advance(10 * time.Second)
	if err := a.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(st.calls) != 1 {
		t.Fatalf("empty window written: %d calls", len(st.calls))
	}
}

func TestAggregatorKeepsWindowsWhilePostgresIsDown(t *testing.T) {
	a, st, clk, _ := newTestAggregator(t, AggregatorConfig{})
	st.fail = errors.New("connection refused")
	var starts []time.Time
	for range 3 {
		starts = append(starts, clk.now().Truncate(time.Microsecond))
		a.ObserveHold("lock:account:1", time.Millisecond)
		clk.advance(10 * time.Second)
		if err := a.Flush(context.Background()); err == nil {
			t.Fatal("flush reported success")
		}
	}
	if a.Pending() != 3 {
		t.Fatalf("pending %d", a.Pending())
	}
	st.fail = nil
	if err := a.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := st.last(t)
	if len(c.starts) != 3 || a.Pending() != 0 {
		t.Fatalf("wrote %d rows, %d pending", len(c.starts), a.Pending())
	}
	for i := range starts {
		if !c.starts[i].Equal(starts[i]) {
			t.Fatalf("window %d start %s, want %s", i, c.starts[i], starts[i])
		}
	}
}

func TestAggregatorDropsOldestBeyondLimit(t *testing.T) {
	a, st, clk, _ := newTestAggregator(t, AggregatorConfig{MaxPendingRows: 2})
	st.fail = errors.New("down")
	var starts []time.Time
	for i := range 5 {
		starts = append(starts, clk.now().Truncate(time.Microsecond))
		a.ObserveHold("lock:account:1", time.Duration(i+1)*time.Millisecond)
		clk.advance(time.Second)
		_ = a.Flush(context.Background())
	}
	st.fail = nil
	if err := a.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := st.last(t)
	if len(c.starts) != 2 || !c.starts[0].Equal(starts[3]) || !c.starts[1].Equal(starts[4]) {
		t.Fatalf("kept %v, want the last two of %v", c.starts, starts)
	}
}

func TestAggregatorConcurrentObservations(t *testing.T) {
	a, st, clk, _ := newTestAggregator(t, AggregatorConfig{})
	const workers, per = 8, 2000
	var wg sync.WaitGroup
	stop := make(chan struct{})
	flushed := make(chan error, 1)
	go func() {
		var err error
		for {
			select {
			case <-stop:
				flushed <- err
				return
			default:
				clk.advance(time.Millisecond)
				if e := a.Flush(context.Background()); e != nil {
					err = e
				}
			}
		}
	}()
	for w := range workers {
		wg.Go(func() {
			for i := range per {
				a.ObserveHold(contracts.LockKey(fmt.Sprintf("lock:account:%d", w*per+i)), time.Duration(i)*time.Microsecond)
			}
		})
	}
	wg.Wait()
	close(stop)
	if err := <-flushed; err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Second)
	if err := a.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, c := range st.calls {
		for i, n := range c.counts {
			h, err := DecodeHistogram(c.data[i])
			if err != nil || int64(h.Count()) != n { //nolint:gosec // small test counts
				t.Fatalf("row %d: count %d, histogram %v %v", i, n, h, err)
			}
			total += n
		}
	}
	if total != workers*per {
		t.Fatalf("flushed %d holds, observed %d", total, workers*per)
	}
}

func TestAggregatorRunFlushesOnShutdown(t *testing.T) {
	a, st, _, _ := newTestAggregator(t, AggregatorConfig{Interval: time.Hour})
	a.ObserveHold("lock:account:1", time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if c := st.last(t); c.counts[0] != 1 {
		t.Fatalf("final flush wrote %v", c.counts)
	}
}

func TestAggregatorRunFlushesPeriodically(t *testing.T) {
	m, _ := contracts.NewMetrics(prometheus.NewRegistry())
	st := &fakeStore{}
	a, err := NewHoldAggregator(AggregatorConfig{GatewayID: "gw", Interval: 10 * time.Millisecond}, AggregatorDeps{Store: st, Metric: m.LockHold})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.ObserveHold("x:1", time.Millisecond)
		st.mu.Lock()
		n := len(st.calls)
		st.mu.Unlock()
		if n >= 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no periodic flushes")
}
