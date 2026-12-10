package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/pgproxy"
	"github.com/IlyaChern12/rubicon/internal/redisproxy"
)

// Execer is the part of pgxpool.Pool the violation store needs.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ViolationStore saves rejections through fence.log_violation as
// rubicon_gateway. It implements pgproxy.ViolationStore.
type ViolationStore struct {
	DB Execer
}

// StoreViolation implements pgproxy.ViolationStore.
func (s ViolationStore) StoreViolation(ctx context.Context, v pgproxy.Violation) error {
	detail, err := violationDetail(v)
	if err != nil {
		return err
	}
	if _, err := s.DB.Exec(ctx, fenceschema.LogViolationQuery, detail); err != nil {
		return fmt.Errorf("fence.log_violation: %w", err)
	}
	return nil
}

// violationDetail returns the DETAIL as sent by the server, completed with
// what the gateway knows. fence.log_violation accepts only the JSON the
// fence schema produces, so a DETAIL that is not JSON cannot be stored.
func violationDetail(v pgproxy.Violation) (string, error) {
	if v.Detail == nil {
		return "", fmt.Errorf("violation detail is not JSON: %q", v.RawDetail)
	}
	_, hasClient := v.Detail["client_id"]
	_, hasGateway := v.Detail["gateway_id"]
	if (hasClient || v.ClientID == "") && (hasGateway || v.GatewayID == "") && v.RawDetail != "" {
		return v.RawDetail, nil
	}
	out := make(map[string]any, len(v.Detail)+2)
	for k, val := range v.Detail {
		out[k] = val
	}
	if !hasClient && v.ClientID != "" {
		out["client_id"] = string(v.ClientID)
	}
	if !hasGateway && v.GatewayID != "" {
		out["gateway_id"] = v.GatewayID
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("encode violation: %w", err)
	}
	return string(b), nil
}

// RedisHolders reads fence:{T}:holder and the PTTL of K in one pipeline. It
// implements pgproxy.HolderReader for the pool-mode epoch source and the
// pre-commit check.
type RedisHolders struct {
	Client redis.Cmdable
}

// ReadHolder implements pgproxy.HolderReader.
func (r RedisHolders) ReadHolder(ctx context.Context, key contracts.LockKey) (pgproxy.Holder, error) {
	var (
		hash *redis.MapStringStringCmd
		pttl *redis.DurationCmd
	)
	_, err := r.Client.Pipelined(ctx, func(p redis.Pipeliner) error {
		hash = p.HGetAll(ctx, key.HolderKey())
		pttl = p.PTTL(ctx, string(key))
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		return pgproxy.Holder{}, fmt.Errorf("read holder: %w", err)
	}
	fields := hash.Val()
	h := pgproxy.Holder{PTTL: pttl.Val()}
	if len(fields) == 0 {
		return h, nil
	}
	h.Found = true
	h.Client = contracts.ClientID(fields[contracts.HolderFieldClient])
	gen, gerr := strconv.ParseInt(fields[contracts.HolderFieldGeneration], 10, 64)
	cnt, cerr := strconv.ParseInt(fields[contracts.HolderFieldCounter], 10, 64)
	if gerr != nil || cerr != nil || gen < 0 || cnt < 0 {
		// A malformed hash is treated as no holder: no epoch is taken from
		// it, and the pre-commit check fails.
		return pgproxy.Holder{PTTL: h.PTTL}, nil
	}
	h.Epoch = contracts.Epoch{Generation: gen, Counter: cnt}
	// go-redis passes PTTL -1 (key without expiry) through as is. Such a
	// lock never expires and counts as held; -2 (no key) stays negative.
	if h.PTTL == -1 {
		h.PTTL = time.Duration(1<<62 - 1)
	}
	return h, nil
}

// CacheEpochs is the sidecar EpochSource: the epochs the Lua acquire
// returned to this gateway, which serves the only pod of the client.
type CacheEpochs struct {
	Cache redisproxy.EpochCache
}

// Epochs implements pgproxy.EpochSource.
func (c CacheEpochs) Epochs(_ context.Context, client contracts.ClientID) (contracts.EpochSet, error) {
	return c.Cache.Snapshot(client), nil
}

// CacheHints lists the keys of the epoch cache. Behind a pool they only say
// which holder hashes to read (docs/contracts.md, section 6).
type CacheHints struct {
	Cache redisproxy.EpochCache
}

// Keys implements pgproxy.KeyHinter.
func (c CacheHints) Keys(client contracts.ClientID) []contracts.LockKey {
	set := c.Cache.Snapshot(client)
	keys := make([]contracts.LockKey, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	return keys
}

// NoHold drops hold times. The telemetry package replaces it with the
// histogram writer.
type NoHold struct{}

// ObserveHold implements redisproxy.HoldObserver.
func (NoHold) ObserveHold(contracts.LockKey, time.Duration) {}
