package redisproxy

import (
	"context"
	"sync"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// CacheEntry is what the gateway knows about a lock a client holds.
type CacheEntry struct {
	Epoch      contracts.Epoch
	AcquiredAt time.Time
	ExpiresAt  time.Time
}

// EpochCache keeps the epochs of the locks each client holds, as returned
// by the Lua acquire. It is not a source of correctness: a key without an
// entry is "unknown", and the PostgreSQL side then relies on fence_state.
// In sidecar mode the PostgreSQL proxy passes these epochs to fence.enter;
// behind a pool it may only use the keys as hints and must read the epochs
// from fence:{T}:holder (docs/contracts.md, section 6).
type EpochCache interface {
	// Put records a successful acquire.
	Put(client contracts.ClientID, key contracts.LockKey, e CacheEntry)
	// Extend moves the expiry of a held lock; it is a no-op for unknown keys.
	Extend(client contracts.ClientID, key contracts.LockKey, expiresAt time.Time)
	// Remove forgets a released lock and returns what was known about it.
	Remove(client contracts.ClientID, key contracts.LockKey) (CacheEntry, bool)
	// Get returns the epoch of a lock that has not expired.
	Get(client contracts.ClientID, key contracts.LockKey) (contracts.Epoch, bool)
	// Snapshot returns the epochs of all unexpired locks of the client.
	Snapshot(client contracts.ClientID) contracts.EpochSet
	// Clear forgets everything; called when the generation changes, since
	// locks taken on the old master may be lost.
	Clear()
}

// MemoryCache is an EpochCache in process memory. Entries expire with the
// lease of the lock.
type MemoryCache struct {
	mu      sync.Mutex
	clients map[contracts.ClientID]map[contracts.LockKey]CacheEntry
	now     func() time.Time
	expired func(key contracts.LockKey, e CacheEntry)
}

// NewMemoryCache returns an empty cache. onExpire, if not nil, is called by
// Sweep for every lock that expired without a release; the proxy uses it
// to report hold times.
func NewMemoryCache(now func() time.Time, onExpire func(key contracts.LockKey, e CacheEntry)) *MemoryCache {
	if now == nil {
		now = time.Now
	}
	return &MemoryCache{
		clients: make(map[contracts.ClientID]map[contracts.LockKey]CacheEntry),
		now:     now,
		expired: onExpire,
	}
}

// Put implements EpochCache.
func (c *MemoryCache) Put(client contracts.ClientID, key contracts.LockKey, e CacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.clients[client]
	if m == nil {
		m = make(map[contracts.LockKey]CacheEntry)
		c.clients[client] = m
	}
	m[key] = e
}

// Extend implements EpochCache.
func (c *MemoryCache) Extend(client contracts.ClientID, key contracts.LockKey, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.clients[client][key]; ok && expiresAt.After(e.ExpiresAt) {
		e.ExpiresAt = expiresAt
		c.clients[client][key] = e
	}
}

// Remove implements EpochCache.
func (c *MemoryCache) Remove(client contracts.ClientID, key contracts.LockKey) (CacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.clients[client]
	e, ok := m[key]
	if !ok {
		return CacheEntry{}, false
	}
	delete(m, key)
	if len(m) == 0 {
		delete(c.clients, client)
	}
	return e, true
}

// Get implements EpochCache.
func (c *MemoryCache) Get(client contracts.ClientID, key contracts.LockKey) (contracts.Epoch, bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.clients[client][key]
	if !ok || !now.Before(e.ExpiresAt) {
		return contracts.Epoch{}, false
	}
	return e.Epoch, true
}

// Snapshot implements EpochCache.
func (c *MemoryCache) Snapshot(client contracts.ClientID) contracts.EpochSet {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(contracts.EpochSet, len(c.clients[client]))
	for k, e := range c.clients[client] {
		if now.Before(e.ExpiresAt) {
			out[k] = e.Epoch
		}
	}
	return out
}

// Clear implements EpochCache.
func (c *MemoryCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.clients)
}

// Len returns the number of entries, expired ones included.
func (c *MemoryCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.clients {
		n += len(m)
	}
	return n
}

// Sweep drops expired entries and reports them to onExpire.
func (c *MemoryCache) Sweep() {
	now := c.now()
	type gone struct {
		key contracts.LockKey
		e   CacheEntry
	}
	var expired []gone
	c.mu.Lock()
	for client, m := range c.clients {
		for k, e := range m {
			if !now.Before(e.ExpiresAt) {
				delete(m, k)
				expired = append(expired, gone{k, e})
			}
		}
		if len(m) == 0 {
			delete(c.clients, client)
		}
	}
	c.mu.Unlock()
	if c.expired != nil {
		for _, g := range expired {
			c.expired(g.key, g.e)
		}
	}
}

// Run sweeps the cache every interval until ctx is done.
func (c *MemoryCache) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.Sweep()
		}
	}
}

// HoldObserver receives lock hold times: from acquire to release, or to
// expiry when the lock was never released.
type HoldObserver interface {
	ObserveHold(key contracts.LockKey, d time.Duration)
}

// HoldOnExpire adapts a HoldObserver to the onExpire callback of
// NewMemoryCache: a lock that expired was held for its whole lease.
func HoldOnExpire(h HoldObserver) func(contracts.LockKey, CacheEntry) {
	return func(key contracts.LockKey, e CacheEntry) {
		h.ObserveHold(key, e.ExpiresAt.Sub(e.AcquiredAt))
	}
}
