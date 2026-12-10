package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Defaults of AggregatorConfig.
const (
	DefaultFlushInterval = 10 * time.Second
	DefaultFlushTimeout  = 5 * time.Second
	// DefaultMaxPendingRows bounds what is kept while PostgreSQL is down:
	// a few patterns for about an hour of 10 s windows.
	DefaultMaxPendingRows = 4096
)

// InsertHoldHistograms writes a batch of windows in one round trip. A retry
// after a lost reply sends the same rows with the same bucket_start, so
// ON CONFLICT DO NOTHING keeps the write idempotent.
const InsertHoldHistograms = `INSERT INTO fence.hold_histogram
    (pattern, gateway_id, bucket_start, window_ms, sample_count, max_hold_ms, histogram)
SELECT t.pattern, $1, t.bucket_start, t.window_ms, t.sample_count, t.max_hold_ms, t.histogram
  FROM unnest($2::text[], $3::timestamptz[], $4::integer[], $5::bigint[], $6::bigint[], $7::bytea[])
       AS t(pattern, bucket_start, window_ms, sample_count, max_hold_ms, histogram)
ON CONFLICT (pattern, gateway_id, bucket_start) DO NOTHING`

// Execer runs a statement on the gateway's service connection as
// rubicon_gateway; *pgxpool.Pool and *pgx.Conn satisfy it.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// AggregatorConfig configures a HoldAggregator.
type AggregatorConfig struct {
	GatewayID string
	// Interval is the length of one window in fence.hold_histogram.
	Interval time.Duration
	// FlushTimeout bounds one write to PostgreSQL.
	FlushTimeout time.Duration
	// MaxPendingRows bounds the windows kept for retry; the oldest are
	// dropped first.
	MaxPendingRows int
	Layout         Layout
	// MaxGeneralized bounds the patterns derived from unmatched keys.
	MaxGeneralized int
}

func (c AggregatorConfig) withDefaults() AggregatorConfig {
	if c.Interval <= 0 {
		c.Interval = DefaultFlushInterval
	}
	if c.FlushTimeout <= 0 {
		c.FlushTimeout = DefaultFlushTimeout
	}
	if c.MaxPendingRows <= 0 {
		c.MaxPendingRows = DefaultMaxPendingRows
	}
	if c.Layout == (Layout{}) {
		c.Layout = DefaultLayout()
	}
	return c
}

// AggregatorDeps are the collaborators of a HoldAggregator. Store is
// required; Metric (rubicon_lock_hold_seconds) may be nil.
type AggregatorDeps struct {
	Store  Execer
	Metric *prometheus.HistogramVec
	Logger *slog.Logger
	Now    func() time.Time
}

type pendingRow struct {
	pattern string
	start   time.Time
	window  time.Duration
	count   uint64
	maxHold time.Duration
	data    []byte
}

// HoldAggregator implements redisproxy.HoldObserver. It keeps one histogram
// per pattern for the current window, exports every hold to
// rubicon_lock_hold_seconds and writes the windows to fence.hold_histogram,
// where the control plane computes lease TTLs from them.
type HoldAggregator struct {
	cfg      AggregatorConfig
	edges    *edges
	patterns *Patterns
	store    Execer
	metric   *prometheus.HistogramVec
	log      *slog.Logger
	now      func() time.Time

	mu      sync.Mutex
	start   time.Time
	current map[string]*Histogram

	// flushMu serializes flushes; pending belongs to the flush in progress.
	flushMu sync.Mutex
	pending []pendingRow
	dropped uint64
}

// NewHoldAggregator validates the configuration and opens the first window.
func NewHoldAggregator(cfg AggregatorConfig, deps AggregatorDeps) (*HoldAggregator, error) {
	if deps.Store == nil {
		return nil, errors.New("telemetry: hold aggregator needs a store")
	}
	cfg = cfg.withDefaults()
	if cfg.GatewayID == "" {
		return nil, errors.New("telemetry: hold aggregator needs a gateway id")
	}
	e, err := newEdges(cfg.Layout)
	if err != nil {
		return nil, err
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &HoldAggregator{
		cfg:      cfg,
		edges:    e,
		patterns: NewPatterns(cfg.MaxGeneralized),
		store:    deps.Store,
		metric:   deps.Metric,
		log:      deps.Logger.With(slog.String("component", "telemetry")),
		now:      deps.Now,
		start:    deps.Now(),
		current:  make(map[string]*Histogram),
	}, nil
}

// Patterns returns the matcher; the gateway updates it with SetMappings
// when a new configuration version is applied.
func (a *HoldAggregator) Patterns() *Patterns { return a.patterns }

// ObserveHold implements redisproxy.HoldObserver.
func (a *HoldAggregator) ObserveHold(key contracts.LockKey, d time.Duration) {
	if d < 0 {
		return
	}
	p := a.patterns.Match(key)
	if a.metric != nil {
		a.metric.WithLabelValues(p).Observe(d.Seconds())
	}
	a.mu.Lock()
	h, ok := a.current[p]
	if !ok {
		h = newHistogram(a.edges)
		a.current[p] = h
	}
	h.Record(d)
	a.mu.Unlock()
}

// rotate closes the current window and returns its rows.
func (a *HoldAggregator) rotate() ([]pendingRow, error) {
	a.mu.Lock()
	now := a.now()
	start, cur := a.start, a.current
	a.start, a.current = now, make(map[string]*Histogram, len(cur))
	a.mu.Unlock()

	window := max(now.Sub(start), time.Millisecond)
	rows := make([]pendingRow, 0, len(cur))
	for p, h := range cur {
		data, err := h.MarshalBinary()
		if err != nil {
			return nil, err
		}
		rows = append(rows, pendingRow{
			pattern: p,
			// PostgreSQL keeps microseconds; a retry must send the same key.
			start:   start.Truncate(time.Microsecond),
			window:  window,
			count:   h.Count(),
			maxHold: h.Max(),
			data:    data,
		})
	}
	return rows, nil
}

// Flush closes the current window and writes it, together with windows
// that failed earlier, to fence.hold_histogram. On error the rows stay
// queued for the next flush.
func (a *HoldAggregator) Flush(ctx context.Context) error {
	a.flushMu.Lock()
	defer a.flushMu.Unlock()
	rows, err := a.rotate()
	if err != nil {
		return err
	}
	a.pending = append(a.pending, rows...)
	if over := len(a.pending) - a.cfg.MaxPendingRows; over > 0 {
		a.pending = append(a.pending[:0:0], a.pending[over:]...)
		a.dropped += uint64(over) //nolint:gosec // over > 0
		a.log.Warn("hold histogram windows dropped", slog.Int("dropped", over), slog.Uint64("dropped_total", a.dropped))
	}
	if len(a.pending) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.FlushTimeout)
	defer cancel()
	if err := a.write(ctx, a.pending); err != nil {
		return fmt.Errorf("telemetry: flush %d hold histogram windows: %w", len(a.pending), err)
	}
	a.pending = a.pending[:0]
	return nil
}

func (a *HoldAggregator) write(ctx context.Context, rows []pendingRow) error {
	n := len(rows)
	patterns := make([]string, n)
	starts := make([]time.Time, n)
	windows := make([]int32, n)
	counts := make([]int64, n)
	maxes := make([]int64, n)
	data := make([][]byte, n)
	for i, r := range rows {
		patterns[i] = r.pattern
		starts[i] = r.start
		windows[i] = int32(min(r.window.Milliseconds(), 1<<31-1)) //nolint:gosec // clamped above
		counts[i] = int64(min(r.count, 1<<63-1))                  //nolint:gosec // clamped above
		maxes[i] = r.maxHold.Milliseconds()
		data[i] = r.data
	}
	_, err := a.store.Exec(ctx, InsertHoldHistograms, a.cfg.GatewayID, patterns, starts, windows, counts, maxes, data)
	return err
}

// Pending returns the number of windows waiting for a successful flush.
func (a *HoldAggregator) Pending() int {
	a.flushMu.Lock()
	defer a.flushMu.Unlock()
	return len(a.pending)
}

// Run flushes every Interval until ctx is done, then once more with
// FlushTimeout so that the last window survives a graceful shutdown.
func (a *HoldAggregator) Run(ctx context.Context) {
	t := time.NewTicker(a.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := a.Flush(context.WithoutCancel(ctx)); err != nil {
				a.log.Error("final hold histogram flush failed", slog.Any("error", err))
			}
			return
		case <-t.C:
			if err := a.Flush(ctx); err != nil && ctx.Err() == nil {
				a.log.Warn("hold histogram flush failed", slog.Any("error", err), slog.Int("pending", a.Pending()))
			}
		}
	}
}
