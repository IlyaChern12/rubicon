package gateway

import (
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// GenerationView reports the current generation; generation.Tracker
// implements it.
type GenerationView interface {
	Current() (replid string, gen int64)
}

// Health combines what the proxies and the background loops know about
// the storages. It implements pgproxy.HealthState, redisproxy.HealthState
// and generation.Health.
type Health struct {
	gen        GenerationView
	failClosed prometheus.Gauge
	log        *slog.Logger

	redis    atomic.Bool
	postgres atomic.Bool

	mu       sync.Mutex
	degraded bool
}

// NewHealth returns a Health that reports nothing available yet. gauge may
// be nil.
func NewHealth(gen GenerationView, gauge prometheus.Gauge, log *slog.Logger) *Health {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	h := &Health{gen: gen, failClosed: gauge, log: log, degraded: true}
	if gauge != nil {
		gauge.Set(1)
	}
	return h
}

// SetRedisAvailable implements redisproxy.HealthState and generation.Health.
func (h *Health) SetRedisAvailable(ok bool) {
	h.redis.Store(ok)
	h.Refresh()
}

// SetPostgresAvailable records whether the service connection to PgBouncer
// works.
func (h *Health) SetPostgresAvailable(ok bool) {
	h.postgres.Store(ok)
}

// RedisAvailable reports the last known state of Redis.
func (h *Health) RedisAvailable() bool { return h.redis.Load() }

// PostgresAvailable reports the last known state of PgBouncer.
func (h *Health) PostgresAvailable() bool { return h.postgres.Load() }

// Generation returns the current generation, 0 before the first one.
func (h *Health) Generation() int64 {
	_, g := h.gen.Current()
	return g
}

// LockServiceAvailable implements pgproxy.HealthState: Redis answers and the
// generation of its master is known. Without both the PostgreSQL proxy
// fails closed on protected tables (NFR-06).
func (h *Health) LockServiceAvailable() bool {
	return h.redis.Load() && h.Generation() > 0
}

// Ready reports whether the gateway can take traffic.
func (h *Health) Ready() bool {
	return h.LockServiceAvailable() && h.postgres.Load()
}

// Refresh updates rubicon_fail_closed and logs transitions. Redis updates
// call it; the generation has no callback of its own, so the background loop
// calls it too.
func (h *Health) Refresh() {
	degraded := !h.LockServiceAvailable()
	h.mu.Lock()
	changed := degraded != h.degraded
	h.degraded = degraded
	h.mu.Unlock()
	if !changed {
		return
	}
	if h.failClosed != nil {
		if degraded {
			h.failClosed.Set(1)
		} else {
			h.failClosed.Set(0)
		}
	}
	if degraded {
		h.log.Warn("lock service unavailable, writes to protected tables fail closed",
			slog.Bool("redis", h.redis.Load()), slog.Int64("generation", h.Generation()))
	} else {
		h.log.Info("lock service available", slog.Int64("generation", h.Generation()))
	}
}
