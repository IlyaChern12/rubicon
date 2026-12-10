package outbox

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/time/rate"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

func TestBackoff(t *testing.T) {
	lo, hi := 100*time.Millisecond, time.Second
	tests := []struct {
		failures int
		ceil     time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{5, time.Second},
		{50, time.Second},
	}
	for _, tt := range tests {
		for range 100 {
			d := backoff(lo, hi, tt.failures)
			if d < tt.ceil/2 || d > tt.ceil {
				t.Fatalf("failures %d: %s outside [%s, %s]", tt.failures, d, tt.ceil/2, tt.ceil)
			}
		}
	}
}

func TestRunLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	boom := errors.New("boom")
	// Two busy steps, one failure, then idle steps until the test stops.
	step := func(context.Context) (int, error) {
		switch calls.Add(1) {
		case 1, 2:
			return 5, nil
		case 3:
			return 0, boom
		case 6:
			cancel()
		}
		return 0, nil
	}
	cfg := LoopConfig{
		PollInterval: time.Millisecond, MinBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond,
		Limiter: rate.NewLimiter(rate.Inf, 10),
	}
	done := make(chan error, 1)
	go func() { done <- RunLoop(ctx, "test", slog.New(slog.DiscardHandler), cfg, step) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
	if calls.Load() != 6 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

// A step that is running when shutdown starts keeps a live context, so it
// can commit what it already uploaded.
func TestRunLoopFinishesStepOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var stepErr error
	step := func(stepCtx context.Context) (int, error) {
		cancel()
		time.Sleep(10 * time.Millisecond)
		stepErr = stepCtx.Err()
		return 1, nil
	}
	if err := RunLoop(ctx, "test", slog.New(slog.DiscardHandler), LoopConfig{}, step); err != nil {
		t.Fatal(err)
	}
	if stepErr != nil {
		t.Fatalf("step context ended with %v", stepErr)
	}
}

func TestMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewMetrics(reg); err == nil {
		t.Fatal("second registration must fail")
	}
	m.setLag(3)
	m.batch(10)
	m.ExportedImages(2)
	m.ExportedImages(0)

	mem := s3store.NewMemory()
	mem.BeforePut = func(string) error { return errors.New("down") }
	st := InstrumentStore(mem, m)
	if _, err := st.PutIfAbsent(context.Background(), "k", nil, ""); err == nil {
		t.Fatal("expected put error")
	}
	if _, err := st.Get(context.Background(), "k"); err == nil {
		t.Fatal("expected get error")
	}

	if v := testutil.ToFloat64(m.Lag); v != 3 {
		t.Fatalf("lag = %v", v)
	}
	if v := testutil.ToFloat64(m.Exported.WithLabelValues(KindEvents)); v != 10 {
		t.Fatalf("exported events = %v", v)
	}
	if v := testutil.ToFloat64(m.Exported.WithLabelValues(KindBeforeImages)); v != 2 {
		t.Fatalf("exported images = %v", v)
	}
	if v := testutil.ToFloat64(m.S3Errors.WithLabelValues(s3OpPut)) + testutil.ToFloat64(m.S3Errors.WithLabelValues(s3OpGet)); v != 2 {
		t.Fatalf("s3 errors = %v", v)
	}
	n, err := testutil.GatherAndCount(reg, contracts.MetricOutboxLagSeconds)
	if err != nil || n != 1 {
		t.Fatalf("lag metric count %d, %v", n, err)
	}

	var nilMetrics *Metrics
	nilMetrics.setLag(1)
	nilMetrics.batch(1)
	nilMetrics.ExportedImages(1)
	nilMetrics.s3Error(s3OpPut)
}

func TestConfigDefaults(t *testing.T) {
	cfg, err := Config{}.withDefaults()
	if err != nil || cfg.BatchSize != DefaultBatchSize || cfg.Prefix != DefaultPrefix || cfg.BeforeImagePrefix == "" {
		t.Fatalf("defaults %+v, %v", cfg, err)
	}
	for _, n := range []int{-1, MaxBatchSize + 1} {
		if _, err := NewExporter(nil, nil, Config{BatchSize: n}, nil, nil); err == nil {
			t.Errorf("batch size %d accepted", n)
		}
	}
}

func TestRetry(t *testing.T) {
	cfg := LoopConfig{MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	log := slog.New(slog.DiscardHandler)
	var calls int
	err := Retry(context.Background(), "test", log, cfg, func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("calls %d, err %v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err = Retry(ctx, "test", log, cfg, func(context.Context) error {
		cancel()
		return errors.New("down")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
