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
	return mr, newRedsyncLocker(cfg, rdb)
}

func TestRedsyncAcquireRelease(t *testing.T) {
	mr, l := newLocker(t, 0)
	ctx := context.Background()
	lease, err := l.Acquire(ctx, "lock:sku:sku-1")
	if err != nil {
		t.Fatal(err)
	}
	if lease.Token() != 0 {
		t.Errorf("redsync lease token = %d, want 0", lease.Token())
	}
	if ttl := mr.TTL("lock:sku:sku-1"); ttl != 30*time.Second {
		t.Errorf("TTL = %s, want 30s", ttl)
	}
	if _, err := l.Acquire(ctx, "lock:sku:sku-1"); !errors.Is(err, inventory.ErrNotAcquired) {
		t.Fatalf("second Acquire() = %v, want ErrNotAcquired", err)
	}
	held, err := lease.Release(ctx)
	if err != nil || !held {
		t.Fatalf("Release() = %v, %v", held, err)
	}
	if mr.Exists("lock:sku:sku-1") {
		t.Error("lock key still exists after release")
	}
}

// TestRedsyncExpiredLease is the baseline failure in miniature: the lock
// expires while its holder is paused and someone else takes it.
func TestRedsyncExpiredLease(t *testing.T) {
	mr, l := newLocker(t, 0)
	ctx := context.Background()
	lease, err := l.Acquire(ctx, "lock:sku:sku-1")
	if err != nil {
		t.Fatal(err)
	}
	mr.FastForward(31 * time.Second)
	other, err := l.Acquire(ctx, "lock:sku:sku-1")
	if err != nil {
		t.Fatalf("Acquire() after expiry = %v", err)
	}
	held, err := lease.Release(ctx)
	if err != nil || held {
		t.Fatalf("Release() of an expired lease = %v, %v; want false, nil", held, err)
	}
	if !mr.Exists("lock:sku:sku-1") {
		t.Fatal("releasing the expired lease deleted the new owner's lock")
	}
	if held, err := other.Release(ctx); err != nil || !held {
		t.Fatalf("Release() of the new owner = %v, %v", held, err)
	}
}

func TestRedsyncWaitsForRelease(t *testing.T) {
	_, l := newLocker(t, 2*time.Second)
	ctx := context.Background()
	lease, err := l.Acquire(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = lease.Release(ctx)
	}()
	if _, err := l.Acquire(ctx, "k"); err != nil {
		t.Fatalf("Acquire() did not wait for release: %v", err)
	}
}

func TestRedsyncRedisDown(t *testing.T) {
	mr, l := newLocker(t, 0)
	mr.Close()
	if _, err := l.Acquire(context.Background(), "k"); err == nil {
		t.Fatal("Acquire() with Redis down returned nil")
	}
}
