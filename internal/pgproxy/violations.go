package pgproxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/journal"
)

// Violation is a 40001 rejection raised by fence.enter or a protection
// trigger. In protect mode the RAISE rolls back the outbox row written in
// the same transaction, so the gateway records the violation again from
// the error DETAIL.
type Violation struct {
	At        time.Time
	GatewayID string
	ClientID  contracts.ClientID
	TraceID   string
	Message   string
	// Detail is the parsed DETAIL JSON; nil when DETAIL was not JSON.
	Detail map[string]any
	// RawDetail is DETAIL as sent by the server.
	RawDetail string
}

// Field returns a string field of the detail.
func (v Violation) Field(name string) string {
	s, _ := v.Detail[name].(string)
	return s
}

// ViolationStore persists a violation over a service connection
// (rubicon_gateway) in its own transaction.
type ViolationStore interface {
	StoreViolation(ctx context.Context, v Violation) error
}

// violationFromError builds a Violation from an ErrorResponse of the
// server. ok is false for errors that are not fence rejections.
func violationFromError(code, message, detail string) (Violation, bool) {
	if code != contracts.SQLStateSerializationFailure || !strings.HasPrefix(message, contracts.ErrorMessagePrefix) {
		return Violation{}, false
	}
	v := Violation{Message: message, RawDetail: detail}
	var d map[string]any
	if json.Unmarshal([]byte(detail), &d) == nil {
		v.Detail = d
	}
	return v, true
}

// ViolationRecorder writes violations asynchronously so that the client
// gets its error without waiting for the service connection. The queue is
// bounded: when it is full, violations are dropped and counted.
type ViolationRecorder struct {
	store   ViolationStore
	sink    journal.Sink
	metrics *contracts.Metrics
	logger  *slog.Logger
	timeout time.Duration

	queue   chan Violation
	dropped atomic.Uint64
	stored  atomic.Uint64
	wg      sync.WaitGroup
	stop    chan struct{}
	once    sync.Once
}

// RecorderOptions configure NewViolationRecorder.
type RecorderOptions struct {
	// Store persists violations; nil keeps only the journal event.
	Store ViolationStore
	// Sink receives write_rejected events; nil discards them.
	Sink    journal.Sink
	Metrics *contracts.Metrics
	Logger  *slog.Logger
	// QueueSize bounds pending violations. Zero means 1024.
	QueueSize int
	// Workers is the number of writers. Zero means 2.
	Workers int
	// Timeout bounds one write. Zero means 5 seconds.
	Timeout time.Duration
}

// NewViolationRecorder starts the writers. Close stops them.
func NewViolationRecorder(opts RecorderOptions) *ViolationRecorder {
	if opts.QueueSize <= 0 {
		opts.QueueSize = 1024
	}
	if opts.Workers <= 0 {
		opts.Workers = 2
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.Sink == nil {
		opts.Sink = journal.Discard{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	r := &ViolationRecorder{
		store:   opts.Store,
		sink:    opts.Sink,
		metrics: opts.Metrics,
		logger:  opts.Logger,
		timeout: opts.Timeout,
		queue:   make(chan Violation, opts.QueueSize),
		stop:    make(chan struct{}),
	}
	if r.metrics != nil {
		// A series that appears with the first violation already at 1 has
		// no increase, and the alert on it would miss that violation.
		for _, mode := range []contracts.Mode{contracts.ModeProtect, contracts.ModeObserve} {
			for _, reason := range append(slices.Clone(knownReasons[:]), reasonUnknown) {
				r.metrics.FenceViolations.WithLabelValues(string(mode), reason)
			}
		}
	}
	for range opts.Workers {
		r.wg.Go(r.worker)
	}
	return r
}

// Submit queues v without blocking. It reports false when v was dropped.
func (r *ViolationRecorder) Submit(v Violation) bool {
	select {
	case <-r.stop:
		r.dropped.Add(1)
		return false
	default:
	}
	select {
	case r.queue <- v:
		return true
	default:
		r.dropped.Add(1)
		r.logger.Warn("violation queue full, record dropped", slog.String("client_id", string(v.ClientID)))
		return false
	}
}

// Dropped returns the number of violations lost to a full queue or to
// failed writes.
func (r *ViolationRecorder) Dropped() uint64 { return r.dropped.Load() }

// Stored returns the number of violations written to the store.
func (r *ViolationRecorder) Stored() uint64 { return r.stored.Load() }

// Close drains the queue and stops the writers.
func (r *ViolationRecorder) Close() {
	r.once.Do(func() {
		close(r.stop)
		r.wg.Wait()
	})
}

func (r *ViolationRecorder) worker() {
	for {
		select {
		case v := <-r.queue:
			r.record(v)
		case <-r.stop:
			for {
				select {
				case v := <-r.queue:
					r.record(v)
				default:
					return
				}
			}
		}
	}
}

func (r *ViolationRecorder) record(v Violation) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()

	mode := contracts.Mode(v.Field("mode"))
	if !mode.Valid() {
		mode = contracts.ModeProtect
	}
	reason := v.Field("reason")
	if r.metrics != nil {
		r.metrics.FenceViolations.WithLabelValues(string(mode), boundedReason(reason)).Inc()
	}

	if r.store != nil {
		if err := r.store.StoreViolation(ctx, v); err != nil {
			r.dropped.Add(1)
			r.logger.Error("store violation", slog.Any("error", err), slog.String("client_id", string(v.ClientID)))
		} else {
			r.stored.Add(1)
		}
	}

	ev := contracts.Event{
		ID:        newEventID(),
		TS:        v.At,
		Type:      contracts.EventWriteRejected,
		GatewayID: v.GatewayID,
		ClientID:  v.ClientID,
		LockKey:   contracts.LockKey(v.Field("lock_key")),
		Table:     v.Field("table"),
		Mode:      mode,
		TraceID:   v.TraceID,
		Details:   map[string]any{"reason": reason, "detail": v.Detail},
	}
	if e, err := contracts.ParseEpoch(v.Field("epoch")); err == nil {
		ev.Epoch = e
	}
	if err := r.sink.Emit(ctx, ev); err != nil {
		r.logger.Error("emit write_rejected", slog.Any("error", err))
	}
}

const reasonUnknown = "unknown"

var knownReasons = [...]string{
	contracts.ReasonStaleEpoch, contracts.ReasonForeignOwner, contracts.ReasonStaleGeneration,
	contracts.ReasonMissingVia, contracts.ReasonMissingEpoch, contracts.ReasonLockServiceUnavailable,
	reasonPrecommitLockLost,
}

// boundedReason keeps the reason label within the known set.
func boundedReason(reason string) string {
	if slices.Contains(knownReasons[:], reason) {
		return reason
	}
	return reasonUnknown
}

func newEventID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}
