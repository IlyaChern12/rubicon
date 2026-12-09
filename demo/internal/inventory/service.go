package inventory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/IlyaChern12/rubicon/demo/internal/pause"
)

// ErrNotAcquired is returned by a Locker that gave up waiting for the lock.
var ErrNotAcquired = errors.New("lock not acquired")

// ErrOutOfStock means the quantity read under the lock was already zero.
var ErrOutOfStock = errors.New("out of stock")

// Locker takes the distributed lock on a key.
type Locker interface {
	Acquire(ctx context.Context, key string) (Lease, error)
}

// Lease is a held lock.
type Lease interface {
	// Token is the fencing token issued with the lock, zero if there is none.
	Token() int64
	// Release reports whether the lock was still ours when it was released;
	// false means it expired and possibly went to someone else.
	Release(ctx context.Context) (bool, error)
}

// Stock is the storage side of a reservation.
type Stock interface {
	ReadQty(ctx context.Context, sku string) (int64, error)
	Write(ctx context.Context, sku string, before, token int64, instance string) error
}

// PlainWrites writes without a fencing token, as an application that trusts
// its lock does.
type PlainWrites struct{ *Store }

// Write implements Stock.
func (p PlainWrites) Write(ctx context.Context, sku string, before, _ int64, instance string) error {
	return p.Reserve(ctx, sku, before, instance)
}

// FencedWrites passes the lock's fencing token to the conditional update.
type FencedWrites struct{ *Store }

// Write implements Stock.
func (f FencedWrites) Write(ctx context.Context, sku string, before, token int64, instance string) error {
	return f.ReserveFenced(ctx, sku, before, token, instance)
}

// Sleeper waits for d or until ctx is done.
type Sleeper func(ctx context.Context, d time.Duration) error

// Sleep is the real Sleeper.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("pause interrupted: %w", ctx.Err())
	}
}

// Pauser inserts the pause between read and write and logs it. The log line
// "pause" with lock_key and duration_ms is the record later matched against
// lock expiry, so its field names should stay stable.
type Pauser struct {
	sampler *pause.Sampler
	log     *slog.Logger
	sleep   Sleeper
	now     func() time.Time
}

// NewPauser builds a Pauser; sleep may be nil for the real clock.
func NewPauser(sampler *pause.Sampler, log *slog.Logger, sleep Sleeper) *Pauser {
	if sleep == nil {
		sleep = Sleep
	}
	return &Pauser{sampler: sampler, log: log, sleep: sleep, now: time.Now}
}

// Pause sleeps for override when it is set, otherwise for the next sampled
// pause, and returns how long it actually slept.
func (p *Pauser) Pause(ctx context.Context, lockKey string, override *time.Duration) (time.Duration, error) {
	planned, source := time.Duration(0), "sampled"
	if override != nil {
		planned, source = *override, "request"
	} else if p.sampler != nil {
		planned = p.sampler.Next()
	}
	if planned <= 0 {
		return 0, nil
	}
	start := p.now()
	err := p.sleep(ctx, planned)
	actual := p.now().Sub(start)
	p.log.InfoContext(ctx, "pause",
		"lock_key", lockKey,
		"source", source,
		"planned_ms", planned.Milliseconds(),
		"duration_ms", actual.Milliseconds(),
		"interrupted", err != nil)
	return actual, err
}

// Result describes one reservation.
type Result struct {
	Instance  string `json:"instance"`
	SKU       string `json:"sku"`
	LockKey   string `json:"lock_key"`
	QtyBefore int64  `json:"qty_before"`
	QtyAfter  int64  `json:"qty_after"`
	PausedMS  int64  `json:"paused_ms"`
	Token     int64  `json:"fence_token,omitempty"`
	// LockHeld is false when the lock had expired by the time of release,
	// that is, the write ran without the lock.
	LockHeld bool `json:"lock_held_at_release"`
}

// Service reserves one unit of stock under a lock: acquire, read, pause,
// write, release.
type Service struct {
	Instance       string
	Locker         Locker
	Stock          Stock
	Pauser         *Pauser
	Log            *slog.Logger
	ReleaseTimeout time.Duration
}

// LockKey returns the lock key the services use for a SKU.
func LockKey(sku string) string { return "lock:sku:" + sku }

// Reserve runs one reservation. On a failed step the returned Result is
// still filled up to that step.
func (s *Service) Reserve(ctx context.Context, sku string, override *time.Duration) (res Result, err error) {
	key := LockKey(sku)
	res = Result{Instance: s.Instance, SKU: sku, LockKey: key}
	lease, err := s.Locker.Acquire(ctx, key)
	if err != nil {
		return res, fmt.Errorf("acquire %s: %w", key, err)
	}
	res.Token = lease.Token()
	// Named results let the deferred release report into the response
	// whether the write ran under an expired lock.
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.ReleaseTimeout)
		defer cancel()
		held, relErr := lease.Release(relCtx)
		res.LockHeld = held
		if relErr != nil || !held {
			s.Log.WarnContext(ctx, "lock lost before release", "lock_key", key, "error", relErr)
		}
	}()

	before, err := s.Stock.ReadQty(ctx, sku)
	if err != nil {
		return res, err
	}
	res.QtyBefore = before
	if before <= 0 {
		return res, ErrOutOfStock
	}
	paused, err := s.Pauser.Pause(ctx, key, override)
	res.PausedMS = paused.Milliseconds()
	if err != nil {
		return res, err
	}
	if err := s.Stock.Write(ctx, sku, before, res.Token, s.Instance); err != nil {
		return res, err
	}
	res.QtyAfter = before - 1
	s.Log.InfoContext(ctx, "reserved", "sku", sku, "qty_before", before, "fence_token", res.Token)
	return res, nil
}
