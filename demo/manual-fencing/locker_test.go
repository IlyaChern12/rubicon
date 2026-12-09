package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/demo/internal/inventory"
)

func newLocker(t *testing.T, wait time.Duration) (*miniredis.Miniredis, inventory.Locker) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cfg := inventory.Config{LockTTL: 30 * time.Second, LockWait: wait, LockRetry: 10 * time.Millisecond}
	return mr, newTokenLocker(cfg, rdb)
}

func TestTokensGrowAcrossOwners(t *testing.T) {
	mr, l := newLocker(t, 0)
	ctx := context.Background()
	a, err := l.Acquire(ctx, "lock:sku:sku-1")
	if err != nil {
		t.Fatal(err)
	}
	if a.Token() != 1 {
		t.Fatalf("first token = %d, want 1", a.Token())
	}
	if _, err := l.Acquire(ctx, "lock:sku:sku-1"); !errors.Is(err, inventory.ErrNotAcquired) {
		t.Fatalf("Acquire() of a held lock = %v", err)
	}
	mr.FastForward(31 * time.Second)
	b, err := l.Acquire(ctx, "lock:sku:sku-1")
	if err != nil {
		t.Fatal(err)
	}
	if b.Token() <= a.Token() {
		t.Fatalf("token after expiry = %d, want > %d", b.Token(), a.Token())
	}
	if held, err := a.Release(ctx); err != nil || held {
		t.Fatalf("Release() of the expired owner = %v, %v", held, err)
	}
	if held, err := b.Release(ctx); err != nil || !held {
		t.Fatalf("Release() of the current owner = %v, %v", held, err)
	}
	if got, _ := mr.Get(tokenKey("lock:sku:sku-1")); got != "2" {
		t.Errorf("token counter = %q, want 2", got)
	}
}

func TestTokenLockerWaitAndErrors(t *testing.T) {
	mr, l := newLocker(t, time.Second)
	ctx := context.Background()
	a, err := l.Acquire(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = a.Release(ctx)
	}()
	if _, err := l.Acquire(ctx, "k"); err != nil {
		t.Fatalf("Acquire() did not wait: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.Acquire(canceledCtx, "k"); err == nil {
		t.Fatal("Acquire() with a canceled context returned nil")
	}

	mr.Close()
	if _, err := a.Release(ctx); err == nil {
		t.Fatal("Release() with Redis down returned nil")
	}
}
