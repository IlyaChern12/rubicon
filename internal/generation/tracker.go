package generation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/journal"
)

// Store obtains generations from PostgreSQL. NextGeneration must be
// idempotent for one replid: every gateway replica that sees the same
// master gets the same generation.
type Store interface {
	NextGeneration(ctx context.Context, replid string) (int64, error)
}

// State is the newest master the gateway knows of.
type State struct {
	Replid     string
	Generation int64
}

// recentLimit bounds the replid-to-generation memo. Sessions on a stale
// master ask for its old replid until they are closed; the memo keeps that
// from reaching PostgreSQL on every acquire.
const recentLimit = 16

// Tracker hands out generations and publishes the current one. It is safe
// for concurrent use; one Tracker serves all sessions of a gateway.
type Tracker struct {
	store     Store
	sink      journal.Sink
	gauge     interface{ Set(float64) }
	log       *slog.Logger
	gatewayID string

	current atomic.Pointer[State]

	mu       sync.Mutex
	recent   map[string]int64
	onChange []func(State)
}

// TrackerOptions are the optional collaborators of a Tracker.
type TrackerOptions struct {
	GatewayID string
	Journal   journal.Sink
	Metrics   *contracts.Metrics
	Logger    *slog.Logger
}

// NewTracker returns a Tracker without a current generation.
func NewTracker(store Store, opts TrackerOptions) *Tracker {
	t := &Tracker{
		store:     store,
		sink:      opts.Journal,
		log:       opts.Logger,
		gatewayID: opts.GatewayID,
		recent:    make(map[string]int64),
	}
	if t.sink == nil {
		t.sink = journal.Discard{}
	}
	if t.log == nil {
		t.log = slog.New(slog.DiscardHandler)
	}
	if opts.Metrics != nil {
		t.gauge = opts.Metrics.Generation
	}
	t.current.Store(&State{})
	return t
}

// OnChange registers f to be called, outside the Tracker's lock, whenever
// the current generation grows. The gateway clears the epoch cache there.
func (t *Tracker) OnChange(f func(State)) {
	t.mu.Lock()
	t.onChange = append(t.onChange, f)
	t.mu.Unlock()
}

// Current returns the newest master_replid and its generation.
func (t *Tracker) Current() (replid string, gen int64) {
	s := t.current.Load()
	return s.Replid, s.Generation
}

// State returns the current state.
func (t *Tracker) State() State { return *t.current.Load() }

// Generation returns the generation of replid, calling the store for a
// replid it has not seen. The current state only moves forward: an old
// replid gets its old generation back without becoming current again.
func (t *Tracker) Generation(ctx context.Context, replid string) (int64, error) {
	if replid == "" {
		return 0, errors.New("generation: empty master_replid")
	}
	if s := t.current.Load(); s.Replid == replid {
		return s.Generation, nil
	}
	t.mu.Lock()
	if gen, ok := t.recent[replid]; ok {
		t.mu.Unlock()
		return gen, nil
	}
	// The lock is held across the store call on purpose: when a failover
	// is detected by many sessions at once, one of them asks PostgreSQL and
	// the rest find the answer in recent.
	gen, err := t.store.NextGeneration(ctx, replid)
	if err != nil {
		t.mu.Unlock()
		return 0, fmt.Errorf("generation for %s: %w", replid, err)
	}
	if len(t.recent) >= recentLimit {
		clear(t.recent)
	}
	t.recent[replid] = gen
	prev := t.current.Load()
	changed := gen > prev.Generation
	var hooks []func(State)
	next := State{Replid: replid, Generation: gen}
	if changed {
		t.current.Store(&next)
		hooks = append(hooks, t.onChange...)
	}
	t.mu.Unlock()

	if changed {
		t.published(ctx, *prev, next)
		for _, f := range hooks {
			f(next)
		}
	}
	return gen, nil
}

func (t *Tracker) published(ctx context.Context, prev, next State) {
	if t.gauge != nil {
		t.gauge.Set(float64(next.Generation))
	}
	t.log.Info("generation changed",
		slog.Int64("generation", next.Generation), slog.String("replid", next.Replid),
		slog.Int64("previous_generation", prev.Generation), slog.String("previous_replid", prev.Replid))
	ev := contracts.Event{
		TS:        time.Now().UTC(),
		Type:      contracts.EventGenerationChanged,
		GatewayID: t.gatewayID,
		Epoch:     contracts.Epoch{Generation: next.Generation},
		Details: map[string]any{
			"replid":              next.Replid,
			"previous_replid":     prev.Replid,
			"previous_generation": prev.Generation,
		},
	}
	if id, err := uuid.NewV7(); err == nil {
		ev.ID = id.String()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := t.sink.Emit(ctx, ev); err != nil {
		t.log.Warn("journal emit failed", slog.Any("err", err))
	}
}
