package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/demo/internal/inventory"
)

type redsyncLocker struct {
	rs    *redsync.Redsync
	ttl   time.Duration
	retry time.Duration
	tries int
}

func newRedsyncLocker(cfg inventory.Config, rdb *redis.Client) inventory.Locker {
	return &redsyncLocker{
		rs:    redsync.New(goredis.NewPool(rdb)),
		ttl:   cfg.LockTTL,
		retry: cfg.LockRetry,
		tries: cfg.Tries(),
	}
}

func (l *redsyncLocker) Acquire(ctx context.Context, key string) (inventory.Lease, error) {
	m := l.rs.NewMutex(key,
		redsync.WithExpiry(l.ttl),
		redsync.WithTries(l.tries),
		redsync.WithRetryDelay(l.retry))
	if err := m.LockContext(ctx); err != nil {
		var taken *redsync.ErrTaken
		if errors.Is(err, redsync.ErrFailed) || errors.As(err, &taken) {
			return nil, fmt.Errorf("%w: %w", inventory.ErrNotAcquired, err)
		}
		return nil, fmt.Errorf("redsync lock: %w", err)
	}
	return redsyncLease{m}, nil
}

type redsyncLease struct{ m *redsync.Mutex }

func (redsyncLease) Token() int64 { return 0 }

func (l redsyncLease) Release(ctx context.Context) (bool, error) {
	ok, err := l.m.UnlockContext(ctx)
	if errors.Is(err, redsync.ErrLockAlreadyExpired) {
		return false, nil
	}
	if err != nil {
		var taken *redsync.ErrTaken
		if errors.As(err, &taken) {
			return false, nil
		}
		return false, fmt.Errorf("redsync unlock: %w", err)
	}
	return ok, nil
}
