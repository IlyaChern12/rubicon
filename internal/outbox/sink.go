package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/journal"
)

// AppendEventsQuery stores a JSON array of gateway events in the outbox.
const AppendEventsQuery = "SELECT fence.append_events($1::jsonb)"

// Journal sink metrics, outside internal/contracts like the exporter ones.
const (
	MetricJournalWrittenTotal = "rubicon_journal_events_written_total"
	MetricJournalDroppedTotal = "rubicon_journal_events_dropped_total"

	// DropQueueFull: the queue was full when the event came.
	DropQueueFull = "queue_full"
	// DropWriteFailed: every attempt to write the batch failed.
	DropWriteFailed = "write_failed"
)

// maxAppendBatch is the limit of fence.append_events.
const maxAppendBatch = 1000

// Execer is satisfied by *pgxpool.Pool and *pgx.Conn.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// SinkConfig tunes Sink. Zero fields take the defaults.
type SinkConfig struct {
	// QueueSize bounds the events waiting to be written; past it events
	// are dropped. Default 8192.
	QueueSize int
	// BatchSize is the most events in one call, at most 1000. Default 256.
	BatchSize int
	// FlushInterval is the longest an event waits for its batch to fill.
	// Default 200 ms.
	FlushInterval time.Duration
	// WriteTimeout bounds one call. Default 2 s.
	WriteTimeout time.Duration
	// Attempts per batch before it is dropped. Default 3.
	Attempts int
}

func (c SinkConfig) withDefaults() (SinkConfig, error) {
	if c.QueueSize <= 0 {
		c.QueueSize = 8192
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 256
	}
	if c.BatchSize > maxAppendBatch {
		return c, fmt.Errorf("outbox: sink batch size %d is above %d", c.BatchSize, maxAppendBatch)
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 200 * time.Millisecond
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 2 * time.Second
	}
	if c.Attempts <= 0 {
		c.Attempts = 3
	}
	return c, nil
}

// Sink is the journal.Sink of the gateway. It writes the events the gateway
// sees outside application transactions (lock operations, fail-closed,
// configuration changes) to fence.outbox_event in batches over its own
// connection, as rubicon_gateway through fence.append_events.
//
// This is not on the path of correctness: Emit never waits for the
// database, and when the queue is full or the database keeps failing,
// events are dropped and counted in rubicon_journal_events_dropped_total.
// Events that PostgreSQL records itself (txn_entered, write_*,
// precommit_rollback) are skipped, so they do not appear twice.
type Sink struct {
	db    Execer
	cfg   SinkConfig
	log   *slog.Logger
	queue chan contracts.Event

	written prometheus.Counter
	dropped *prometheus.CounterVec

	mu         sync.Mutex
	lastWarn   time.Time
	unreported int
}

var _ journal.Sink = (*Sink)(nil)

// NewSink returns a sink writing through db. reg may be nil. Run must be
// running for events to reach the database.
func NewSink(db Execer, cfg SinkConfig, logger *slog.Logger, reg prometheus.Registerer) (*Sink, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Sink{
		db:    db,
		cfg:   cfg,
		log:   logger,
		queue: make(chan contracts.Event, cfg.QueueSize),
		written: prometheus.NewCounter(prometheus.CounterOpts{
			Name: MetricJournalWrittenTotal,
			Help: "Gateway journal events written to the outbox.",
		}),
		dropped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricJournalDroppedTotal,
			Help: "Gateway journal events lost before reaching the outbox, by reason.",
		}, []string{contracts.LabelReason}),
	}
	s.dropped.WithLabelValues(DropQueueFull)
	s.dropped.WithLabelValues(DropWriteFailed)
	if reg != nil {
		for _, c := range []prometheus.Collector{s.written, s.dropped} {
			if err := reg.Register(c); err != nil {
				return nil, fmt.Errorf("outbox: register metric: %w", err)
			}
		}
	}
	return s, nil
}

// GatewayEvent reports whether events of type t are written by the gateway
// rather than by PostgreSQL.
func GatewayEvent(t contracts.EventType) bool {
	switch t {
	case contracts.EventLockAcquired, contracts.EventLockExtended, contracts.EventLockReleased,
		contracts.EventGenerationChanged, contracts.EventFailClosed, contracts.EventConfigApplied:
		return true
	default:
		return false
	}
}

// Emit implements journal.Sink. It only queues the event; a full queue
// drops it and counts the loss instead of returning an error, so callers on
// the hot path do not log every lost event.
func (s *Sink) Emit(_ context.Context, ev contracts.Event) error {
	if !ev.Type.Valid() {
		return fmt.Errorf("outbox: unknown event type %q", ev.Type)
	}
	if !GatewayEvent(ev.Type) {
		return nil
	}
	if ev.GatewayID == "" {
		return errors.New("outbox: event without gateway_id")
	}
	if ev.ID == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("outbox: event id: %w", err)
		}
		ev.ID = id.String()
	}
	if ev.TS.IsZero() {
		ev.TS = time.Now()
	}
	select {
	case s.queue <- ev:
	default:
		s.drop(DropQueueFull, 1)
	}
	return nil
}

// Run writes queued events until ctx is done, then writes what is left
// within WriteTimeout and returns nil.
func (s *Sink) Run(ctx context.Context) error {
	t := time.NewTicker(s.cfg.FlushInterval)
	defer t.Stop()
	batch := make([]contracts.Event, 0, s.cfg.BatchSize)
	for {
		select {
		case <-ctx.Done():
			s.drain(context.WithoutCancel(ctx), batch)
			return nil
		case ev := <-s.queue:
			batch = append(batch, ev)
			if len(batch) >= s.cfg.BatchSize {
				s.flush(ctx, batch)
				batch = batch[:0]
			}
		case <-t.C:
			if len(batch) > 0 {
				s.flush(ctx, batch)
				batch = batch[:0]
			}
		}
	}
}

func (s *Sink) drain(ctx context.Context, batch []contracts.Event) {
	deadline := time.Now().Add(s.cfg.WriteTimeout)
	for {
		select {
		case ev := <-s.queue:
			batch = append(batch, ev)
			if len(batch) < s.cfg.BatchSize {
				continue
			}
		default:
		}
		if len(batch) == 0 {
			return
		}
		if time.Now().After(deadline) {
			s.drop(DropWriteFailed, len(batch)+len(s.queue))
			return
		}
		if err := s.write(ctx, batch); err != nil {
			s.drop(DropWriteFailed, len(batch))
		}
		batch = batch[:0]
	}
}

// flush writes the batch, retrying while attempts are left and ctx lasts;
// a batch that could not be written is dropped.
func (s *Sink) flush(ctx context.Context, batch []contracts.Event) {
	for attempt := 1; ; attempt++ {
		err := s.write(ctx, batch)
		if err == nil {
			return
		}
		if attempt >= s.cfg.Attempts || ctx.Err() != nil {
			s.drop(DropWriteFailed, len(batch))
			return
		}
		sleep(ctx, time.Duration(attempt)*100*time.Millisecond)
	}
}

// write sends one batch. A call that has started is not cut short by
// shutdown, only by WriteTimeout.
func (s *Sink) write(ctx context.Context, batch []contracts.Event) error {
	payload, err := encodeAppend(batch)
	if err == nil {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.WriteTimeout)
		_, err = s.db.Exec(wctx, AppendEventsQuery, payload)
		cancel()
	}
	if err != nil {
		s.log.WarnContext(ctx, "journal write failed", slog.Int("events", len(batch)), slog.Any("error", err))
		return err
	}
	s.written.Add(float64(len(batch)))
	return nil
}

func (s *Sink) drop(reason string, n int) {
	if n <= 0 {
		return
	}
	s.dropped.WithLabelValues(reason).Add(float64(n))
	s.mu.Lock()
	s.unreported += n
	now := time.Now()
	report := now.Sub(s.lastWarn) >= 10*time.Second
	var count int
	if report {
		count, s.unreported, s.lastWarn = s.unreported, 0, now
	}
	s.mu.Unlock()
	if report {
		s.log.Warn("journal events dropped", slog.String("reason", reason), slog.Int("events", count))
	}
}

// appendEvent is the element of the fence.append_events argument.
type appendEvent struct {
	ID        string         `json:"id"`
	TS        string         `json:"ts"`
	Type      string         `json:"type"`
	GatewayID string         `json:"gateway_id"`
	ClientID  string         `json:"client_id,omitempty"`
	LockKey   string         `json:"lock_key,omitempty"`
	Epoch     string         `json:"epoch,omitempty"`
	Table     string         `json:"table,omitempty"`
	Mode      string         `json:"mode,omitempty"`
	TraceID   string         `json:"trace_id,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

func encodeAppend(batch []contracts.Event) (string, error) {
	out := make([]appendEvent, len(batch))
	for i := range batch {
		ev := &batch[i]
		out[i] = appendEvent{
			ID:        ev.ID,
			TS:        ev.TS.UTC().Format(time.RFC3339Nano),
			Type:      string(ev.Type),
			GatewayID: ev.GatewayID,
			ClientID:  string(ev.ClientID),
			LockKey:   string(ev.LockKey),
			Table:     ev.Table,
			Mode:      string(ev.Mode),
			TraceID:   ev.TraceID,
			Details:   ev.Details,
		}
		if !ev.Epoch.IsZero() {
			out[i].Epoch = ev.Epoch.String()
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("outbox: encode events: %w", err)
	}
	return string(b), nil
}
