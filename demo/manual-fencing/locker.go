package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/demo/internal/inventory"
)

// The token counter shares the hash tag of the lock key, so both keys stay in
// one slot if the stand ever moves to Redis Cluster.
var acquireScript = redis.NewScript(`
if redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
  return redis.call('INCR', KEYS[2])
end
return 0
`)

var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

func tokenKey(lockKey string) string { return "fencing:{" + lockKey + "}:token" }

type tokenLocker struct {
	rdb   redis.Scripter
	ttl   time.Duration
	retry time.Duration
	tries int
}

func newTokenLocker(cfg inventory.Config, rdb *redis.Client) inventory.Locker {
	return &tokenLocker{rdb: rdb, ttl: cfg.LockTTL, retry: cfg.LockRetry, tries: cfg.Tries()}
}

func (l *tokenLocker) Acquire(ctx context.Context, key string) (inventory.Lease, error) {
	value, err := randomValue()
	if err != nil {
		return nil, err
	}
	keys := []string{key, tokenKey(key)}
	for attempt := range l.tries {
		if attempt > 0 {
			if err := inventory.Sleep(ctx, l.retry); err != nil {
				return nil, err
			}
		}
		token, err := acquireScript.Run(ctx, l.rdb, keys, value, l.ttl.Milliseconds()).Int64()
		if err != nil {
			return nil, fmt.Errorf("acquire %s: %w", key, err)
		}
		if token > 0 {
			return &tokenLease{rdb: l.rdb, key: key, value: value, token: token}, nil
		}
	}
	return nil, fmt.Errorf("%w: %s after %d attempts", inventory.ErrNotAcquired, key, l.tries)
}

type tokenLease struct {
	rdb   redis.Scripter
	key   string
	value string
	token int64
}

func (l *tokenLease) Token() int64 { return l.token }

func (l *tokenLease) Release(ctx context.Context) (bool, error) {
	n, err := releaseScript.Run(ctx, l.rdb, []string{l.key}, l.value).Int64()
	if err != nil {
		return false, fmt.Errorf("release %s: %w", l.key, err)
	}
	return n == 1, nil
}

func randomValue() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("lock value: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
