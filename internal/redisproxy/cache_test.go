package redisproxy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestMemoryCache(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	var expired []contracts.LockKey
	var holds []time.Duration
	c := NewMemoryCache(clk.now, func(k contracts.LockKey, e CacheEntry) {
		expired = append(expired, k)
		holds = append(holds, e.ExpiresAt.Sub(e.AcquiredAt))
	})
	e1 := contracts.Epoch{Generation: 3, Counter: 7}
	c.Put("a", "k1", CacheEntry{Epoch: e1, AcquiredAt: clk.now(), ExpiresAt: clk.now().Add(time.Second)})
	c.Put("a", "k2", CacheEntry{Epoch: contracts.Epoch{Generation: 3, Counter: 8}, AcquiredAt: clk.now(), ExpiresAt: clk.now().Add(5 * time.Second)})
	c.Put("b", "k1", CacheEntry{Epoch: e1, AcquiredAt: clk.now(), ExpiresAt: clk.now().Add(time.Second)})

	if got, ok := c.Get("a", "k1"); !ok || got != e1 {
		t.Fatalf("Get = %v, %v", got, ok)
	}
	if _, ok := c.Get("a", "nope"); ok {
		t.Fatal("unknown key found")
	}
	if snap := c.Snapshot("a"); len(snap) != 2 {
		t.Fatalf("Snapshot = %v", snap)
	}

	c.Extend("a", "k1", clk.now().Add(3*time.Second))
	c.Extend("a", "k1", clk.now().Add(time.Millisecond)) // never shortens
	c.Extend("a", "missing", clk.now().Add(time.Hour))
	clk.add(2 * time.Second)
	if _, ok := c.Get("a", "k1"); !ok {
		t.Fatal("extended entry expired")
	}
	if _, ok := c.Get("b", "k1"); ok {
		t.Fatal("expired entry returned")
	}
	if snap := c.Snapshot("b"); len(snap) != 0 {
		t.Fatalf("Snapshot with expired = %v", snap)
	}

	c.Sweep()
	if len(expired) != 1 || expired[0] != "k1" || holds[0] != time.Second {
		t.Fatalf("expired = %v %v", expired, holds)
	}
	if c.Len() != 2 {
		t.Fatalf("Len = %d", c.Len())
	}
	if e, ok := c.Remove("a", "k2"); !ok || e.Epoch.Counter != 8 {
		t.Fatalf("Remove = %v, %v", e, ok)
	}
	if _, ok := c.Remove("a", "k2"); ok {
		t.Fatal("double remove")
	}
	c.Clear()
	if c.Len() != 0 {
		t.Fatal("Clear left entries")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx, time.Millisecond); close(done) }()
	cancel()
	<-done
}

type holdFunc func(contracts.LockKey, time.Duration)

func (f holdFunc) ObserveHold(k contracts.LockKey, d time.Duration) { f(k, d) }

func TestHoldOnExpire(t *testing.T) {
	var got time.Duration
	HoldOnExpire(holdFunc(func(_ contracts.LockKey, d time.Duration) { got = d }))(
		"k", CacheEntry{AcquiredAt: time.Unix(0, 0), ExpiresAt: time.Unix(1, 0)},
	)
	if got != time.Second {
		t.Fatalf("hold = %v", got)
	}
}
