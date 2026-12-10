package redisproxy

import (
	"context"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// TestFR02_EpochsNeverDecreaseAcrossRestarts acquires one key through
// three proxies that are restarted in random order; the epoch recorded for
// the key must grow with every acquire. The proxies keep no state, so a
// restart must not matter.
func TestFR02_EpochsNeverDecreaseAcrossRestarts(t *testing.T) {
	f := newFakeMaster(t)
	gens := newFakeGens()
	ctx := context.Background()
	release := redis.NewScript(readTestScript(t, "redsync-v4.18.2/release.lua"))

	type replica struct {
		tp *testProxy
		c  *redis.Client
	}
	start := func() replica {
		tp := startProxy(t, f.Addr(), Config{}, func(d *Deps) { d.Generations = gens })
		return replica{tp: tp, c: tp.client(t, 3)}
	}
	replicas := []replica{start(), start(), start()}

	for seed := range uint64(5) {
		rnd := rand.New(rand.NewPCG(seed, 42))
		var last contracts.Epoch
		key := "lock:restart:" + strconv.FormatUint(seed, 10)
		for i := range 60 {
			if rnd.IntN(10) == 0 {
				j := rnd.IntN(len(replicas))
				_ = replicas[j].c.Close()
				replicas[j] = start()
			}
			r := replicas[rnd.IntN(len(replicas))]
			tok := "tok-" + strconv.Itoa(i)
			ok, err := r.c.SetNX(ctx, key, tok, 10*time.Second).Result()
			if err != nil || !ok {
				t.Fatalf("seed %d acquire %d = %v, %v", seed, i, ok, err)
			}
			h := holder(t, f, contracts.LockKey(key))
			e, err := contracts.ParseEpoch(h["gen"] + ":" + h["cnt"])
			if err != nil {
				t.Fatal(err)
			}
			if e.Compare(last) <= 0 {
				t.Fatalf("seed %d acquire %d: epoch %v after %v", seed, i, e, last)
			}
			last = e
			if err := release.Run(ctx, r.c, []string{key}, tok).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
}
