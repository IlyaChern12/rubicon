package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/pgproxy"
	"github.com/IlyaChern12/rubicon/internal/redisproxy"
)

func TestViolationStore(t *testing.T) {
	raw := `{"type":"write_rejected","reason":"missing_epoch","stage":"trigger","mode":"protect","client_id":"pod-a","gateway_id":"gw|n|m"}`
	var detail map[string]any
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		v    pgproxy.Violation
		want map[string]any
		err  string
	}{
		{"server detail as is", pgproxy.Violation{RawDetail: raw, Detail: detail, ClientID: "pod-a", GatewayID: "gw"}, detail, ""},
		{"completed", pgproxy.Violation{
			RawDetail: `{"reason":"stale_epoch","stage":"enter","mode":"protect"}`,
			Detail:    map[string]any{"reason": "stale_epoch", "stage": "enter", "mode": "protect"},
			ClientID:  "pod-b", GatewayID: "gw-2",
		}, map[string]any{"reason": "stale_epoch", "stage": "enter", "mode": "protect", "client_id": "pod-b", "gateway_id": "gw-2"}, ""},
		{"not json", pgproxy.Violation{RawDetail: "oops", Message: "rubicon: x"}, nil, "not JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := &fakeDB{}
			err := ViolationStore{DB: db}.StoreViolation(context.Background(), tt.v)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(db.execs) != 1 || db.execs[0] != fenceschema.LogViolationQuery {
				t.Fatalf("execs = %v", db.execs)
			}
			var got map[string]any
			arg, _ := db.args[0][0].(string)
			if err := json.Unmarshal([]byte(arg), &got); err != nil {
				t.Fatal(err)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s = %v, want %v", k, got[k], v)
				}
			}
		})
	}
	db := &fakeDB{execErr: errors.New("down")}
	err := ViolationStore{DB: db}.StoreViolation(context.Background(), pgproxy.Violation{RawDetail: raw, Detail: detail})
	if err == nil || !strings.Contains(err.Error(), "fence.log_violation") {
		t.Fatalf("exec error: %v", err)
	}
}

func TestRedisHolders(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	h := RedisHolders{Client: rdb}
	ctx := context.Background()
	key := contracts.LockKey("lock:account:42")

	got, err := h.ReadHolder(ctx, key)
	if err != nil || got.Found || got.PTTL > 0 {
		t.Fatalf("no lock: %+v %v", got, err)
	}

	mr.HSet(key.HolderKey(), "client", "pod-a", "gen", "3", "cnt", "8", "token", "t")
	if err := mr.Set(string(key), "t"); err != nil {
		t.Fatal(err)
	}
	mr.SetTTL(string(key), 30*time.Second)
	got, err = h.ReadHolder(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Client != "pod-a" || got.Epoch != (contracts.Epoch{Generation: 3, Counter: 8}) || got.PTTL <= 0 {
		t.Fatalf("holder = %+v", got)
	}

	// Set drops the expiry.
	if err := mr.Set(string(key), "t"); err != nil {
		t.Fatal(err)
	}
	got, _ = h.ReadHolder(ctx, key)
	if got.PTTL < time.Hour {
		t.Fatalf("a lock without expiry is held: %+v", got)
	}

	mr.HSet(key.HolderKey(), "gen", "x")
	got, _ = h.ReadHolder(ctx, key)
	if got.Found || !got.Epoch.IsZero() {
		t.Fatalf("malformed holder must not yield an epoch: %+v", got)
	}

	mr.SetError("LOADING")
	if _, err := h.ReadHolder(ctx, key); err == nil {
		t.Fatal("redis error must surface")
	}
}

func TestCacheAdapters(t *testing.T) {
	c := redisproxy.NewMemoryCache(nil, nil)
	exp := time.Now().Add(time.Minute)
	c.Put("pod-a", "lock:a", redisproxy.CacheEntry{Epoch: contracts.Epoch{Generation: 1, Counter: 2}, ExpiresAt: exp})
	c.Put("pod-a", "lock:b", redisproxy.CacheEntry{Epoch: contracts.Epoch{Generation: 1, Counter: 3}, ExpiresAt: exp})
	c.Put("pod-b", "lock:c", redisproxy.CacheEntry{Epoch: contracts.Epoch{Generation: 1, Counter: 4}, ExpiresAt: exp})

	set, err := CacheEpochs{Cache: c}.Epochs(context.Background(), "pod-a")
	if err != nil || len(set) != 2 || set["lock:b"].Counter != 3 {
		t.Fatalf("epochs = %v %v", set, err)
	}
	keys := CacheHints{Cache: c}.Keys("pod-a")
	if len(keys) != 2 {
		t.Fatalf("keys = %v", keys)
	}
	if len(CacheHints{Cache: c}.Keys("pod-z")) != 0 {
		t.Fatal("unknown client has no hints")
	}
	NoHold{}.ObserveHold("lock:a", time.Second)
}
