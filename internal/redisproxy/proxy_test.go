package redisproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/lockproto"
)

func readTestScript(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("../lockproto/testdata/scripts/" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func holder(t *testing.T, f *fakeMaster, key contracts.LockKey) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, field := range []string{contracts.HolderFieldClient, contracts.HolderFieldToken, contracts.HolderFieldGeneration, contracts.HolderFieldCounter, contracts.HolderFieldTTLMS} {
		out[field] = f.mr.HGet(key.HolderKey(), field)
	}
	return out
}

func TestFR01_PassThrough(t *testing.T) {
	for _, proto := range []int{2, 3} {
		t.Run(map[int]string{2: "resp2", 3: "resp3"}[proto], func(t *testing.T) {
			f := newFakeMaster(t)
			tp := startProxy(t, f.Addr(), Config{}, nil)
			c := tp.client(t, proto)
			ctx := context.Background()

			if err := c.Set(ctx, "a", "1", 0).Err(); err != nil {
				t.Fatal(err)
			}
			if v, err := c.Get(ctx, "a").Result(); err != nil || v != "1" {
				t.Fatalf("GET = %q, %v", v, err)
			}
			if err := c.Get(ctx, "missing").Err(); !errors.Is(err, redis.Nil) {
				t.Fatalf("GET missing = %v", err)
			}
			if err := c.Do(ctx, "NOSUCHCOMMAND").Err(); err == nil || !strings.Contains(err.Error(), "unknown command") {
				t.Fatalf("unknown command error = %v", err)
			}
			if v, err := c.HSet(ctx, "h", "f", "v").Result(); err != nil || v != 1 {
				t.Fatalf("HSET = %d, %v", v, err)
			}
			if m, err := c.HGetAll(ctx, "h").Result(); err != nil || m["f"] != "v" {
				t.Fatalf("HGETALL = %v, %v", m, err)
			}

			// A plain SET NX without a lease is not a lock acquire.
			if ok, err := c.SetNX(ctx, "plain", "v", 0).Result(); err != nil || !ok {
				t.Fatalf("SETNX = %v, %v", ok, err)
			}
			if f.mr.Exists(contracts.LockKey("plain").EpochKey()) {
				t.Fatal("epoch created for SET NX without lease")
			}

			pipe := c.Pipeline()
			incr := pipe.Incr(ctx, "n")
			get := pipe.Get(ctx, "a")
			del := pipe.Del(ctx, "a")
			if _, err := pipe.Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if incr.Val() != 1 || get.Val() != "1" || del.Val() != 1 {
				t.Fatalf("pipeline = %d %q %d", incr.Val(), get.Val(), del.Val())
			}

			tx := c.TxPipeline()
			tx.Set(ctx, "t", "x", 0)
			tg := tx.Get(ctx, "t")
			if _, err := tx.Exec(ctx); err != nil || tg.Val() != "x" {
				t.Fatalf("MULTI/EXEC = %q, %v", tg.Val(), err)
			}
			if tp.health.ok.Load() != 1 {
				t.Fatal("health not reported as available")
			}
		})
	}
}

func TestFR02_AcquireSetNX(t *testing.T) {
	for _, proto := range []int{2, 3} {
		t.Run(map[int]string{2: "resp2", 3: "resp3"}[proto], func(t *testing.T) {
			f := newFakeMaster(t)
			tp := startProxy(t, f.Addr(), Config{GatewayID: "gw-1"}, nil)
			c := tp.client(t, proto)
			ctx := context.Background()
			key := contracts.LockKey("lock:{account:42}")

			ok, err := c.SetNX(ctx, string(key), "tok-1", 1500*time.Millisecond).Result()
			if err != nil || !ok {
				t.Fatalf("first SET NX = %v, %v", ok, err)
			}
			ok, err = c.SetNX(ctx, string(key), "tok-2", 1500*time.Millisecond).Result()
			if err != nil || ok {
				t.Fatalf("second SET NX = %v, %v", ok, err)
			}
			if v, _ := f.mr.Get(string(key)); v != "tok-1" {
				t.Fatalf("lock value = %q", v)
			}
			if f.mr.TTL(string(key)) != 1500*time.Millisecond {
				t.Fatalf("lock ttl = %v", f.mr.TTL(string(key)))
			}
			h := holder(t, f, key)
			want := map[string]string{"client": "billing-0", "token": "tok-1", "gen": "1", "cnt": "1", "ttl_ms": "1500"}
			for k, v := range want {
				if h[k] != v {
					t.Fatalf("holder[%s] = %q, want %q (%v)", k, h[k], v, h)
				}
			}
			if key.EpochKey() != "fence:{account:42}:epoch" {
				t.Fatalf("epoch key = %s", key.EpochKey())
			}
			if f.mr.TTL(key.EpochKey()) != 0 || f.mr.TTL(key.HolderKey()) != 0 {
				t.Fatal("service keys must not expire")
			}

			evs := tp.sink.ofType(contracts.EventLockAcquired)
			if len(evs) != 1 || evs[0].Epoch != (contracts.Epoch{Generation: 1, Counter: 1}) || evs[0].GatewayID != "gw-1" || evs[0].ID == "" {
				t.Fatalf("events = %+v", evs)
			}
			if e, ok := tp.cache.Get("billing-0", key); !ok || e.String() != "1:1" {
				t.Fatalf("cache = %v, %v", e, ok)
			}

			// Expire and take it again: the counter grows.
			f.mr.FastForward(2 * time.Second)
			if ok, err := c.SetNX(ctx, string(key), "tok-3", time.Second).Result(); err != nil || !ok {
				t.Fatalf("SET NX after expiry = %v, %v", ok, err)
			}
			if got := holder(t, f, key)["cnt"]; got != "2" {
				t.Fatalf("cnt after second acquire = %s", got)
			}
		})
	}
}

func TestFR01_Redsync(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	c := tp.client(t, 3)
	ctx := context.Background()
	rs := redsync.New(goredis.NewPool(c))

	m := rs.NewMutex("lock:account:7", redsync.WithExpiry(8*time.Second), redsync.WithTries(1))
	if err := m.LockContext(ctx); err != nil {
		t.Fatal(err)
	}
	other := rs.NewMutex("lock:account:7", redsync.WithTries(1))
	if err := other.LockContext(ctx); err == nil {
		t.Fatal("second mutex acquired a held lock")
	}
	if ok, err := m.ExtendContext(ctx); err != nil || !ok {
		t.Fatalf("extend = %v, %v", ok, err)
	}
	if ok, err := m.UnlockContext(ctx); err != nil || !ok {
		t.Fatalf("unlock = %v, %v", ok, err)
	}
	if len(tp.sink.ofType(contracts.EventLockExtended)) != 1 || len(tp.sink.ofType(contracts.EventLockReleased)) != 1 {
		t.Fatalf("events = %+v", tp.sink.events)
	}
	if _, ok := tp.cache.Get("billing-0", "lock:account:7"); ok {
		t.Fatal("released lock still cached")
	}
	if tp.holds.n != 1 {
		t.Fatalf("hold observations = %d", tp.holds.n)
	}
	if !f.mr.Exists(contracts.LockKey("lock:account:7").EpochKey()) {
		t.Fatal("epoch counter deleted on release")
	}

	// SetNXOnExtend: the extension re-acquires an expired lock with a new epoch.
	m2 := rs.NewMutex("lock:account:8", redsync.WithExpiry(time.Second), redsync.WithSetNXOnExtend(), redsync.WithTries(1))
	if err := m2.LockContext(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := m2.ExtendContext(ctx); err != nil || !ok {
		t.Fatalf("extend held = %v, %v", ok, err)
	}
	f.mr.FastForward(2 * time.Second)
	if ok, err := m2.ExtendContext(ctx); err != nil || !ok {
		t.Fatalf("extend expired = %v, %v", ok, err)
	}
	if got := holder(t, f, "lock:account:8")["cnt"]; got != "2" {
		t.Fatalf("cnt after re-acquire by extend = %s", got)
	}
}

func TestFR01_RedissonScripts(t *testing.T) {
	for _, dir := range []string{"redisson-3.17.7", "redisson-4.x"} {
		t.Run(dir, func(t *testing.T) {
			f := newFakeMaster(t)
			tp := startProxy(t, f.Addr(), Config{}, nil)
			c := tp.client(t, 2)
			ctx := context.Background()
			key := "inventory:sku:9"
			lock := redis.NewScript(readTestScript(t, dir+"/lock.lua"))

			// go-redis tries EVALSHA first; the gateway has not seen the text
			// yet and answers NOSCRIPT, then the client sends EVAL.
			if err := lock.Run(ctx, c, []string{key}, 30000, "u:1").Err(); !errors.Is(err, redis.Nil) {
				t.Fatalf("acquire = %v", err)
			}
			if err := lock.Run(ctx, c, []string{key}, 30000, "u:1").Err(); !errors.Is(err, redis.Nil) {
				t.Fatalf("re-entry = %v", err)
			}
			pttl, err := lock.Run(ctx, c, []string{key}, 30000, "u:2").Int64()
			if err != nil || pttl <= 0 || pttl > 30000 {
				t.Fatalf("other thread = %d, %v", pttl, err)
			}
			if got := f.mr.HGet(key, "u:1"); got != "2" {
				t.Fatalf("hold count = %q", got)
			}
			h := holder(t, f, contracts.LockKey(key))
			if h["cnt"] != "1" || h["token"] != "u:1" {
				t.Fatalf("re-entry changed the epoch: %v", h)
			}

			if dir == "redisson-3.17.7" {
				renew := redis.NewScript(readTestScript(t, dir+"/renew.lua"))
				if v, err := renew.Run(ctx, c, []string{key}, 30000, "u:1").Int64(); err != nil || v != 1 {
					t.Fatalf("renew = %d, %v", v, err)
				}
				unlock := redis.NewScript(readTestScript(t, dir+"/unlock.lua"))
				keys := []string{key, "redisson_lock__channel:{" + key + "}"}
				if v, err := unlock.Run(ctx, c, keys, 0, 30000, "u:1").Int64(); err != nil || v != 0 {
					t.Fatalf("partial unlock = %d, %v", v, err)
				}
				if v, err := unlock.Run(ctx, c, keys, 0, 30000, "u:1").Int64(); err != nil || v != 1 {
					t.Fatalf("unlock = %d, %v", v, err)
				}
			} else {
				renew := redis.NewScript(readTestScript(t, dir+"/renew_batch.lua"))
				if v, err := renew.Run(ctx, c, []string{key}, 30000, "u:1").Int64Slice(); err != nil || len(v) != 1 || v[0] != 1 {
					t.Fatalf("batch renew = %v, %v", v, err)
				}
				unlock := redis.NewScript(readTestScript(t, dir+"/unlock.lua"))
				keys := []string{key, "redisson_lock__channel:{" + key + "}", "redisson_unlock_latch:{" + key + "}:r1"}
				if v, err := unlock.Run(ctx, c, keys, 0, 30000, "u:1", "PUBLISH", 5000).Int64(); err != nil || v != 0 {
					t.Fatalf("partial unlock = %d, %v", v, err)
				}
				c.Del(ctx, keys[2])
				if v, err := unlock.Run(ctx, c, keys, 0, 30000, "u:1", "PUBLISH", 5000).Int64(); err != nil || v != 1 {
					t.Fatalf("unlock = %d, %v", v, err)
				}
			}
			if n := len(tp.sink.ofType(contracts.EventLockReleased)); n != 1 {
				t.Fatalf("%d release events", n)
			}
			if n := len(tp.sink.ofType(contracts.EventLockAcquired)); n != 1 {
				t.Fatalf("%d acquire events", n)
			}
		})
	}
}

func TestFR08_LeaseOnlyIncreases(t *testing.T) {
	f := newFakeMaster(t)
	ttl := fixedTTL{"long": 20 * time.Second, "short": 100 * time.Millisecond, "capped": time.Hour}
	tp := startProxy(t, f.Addr(), Config{MaxTTL: time.Minute}, func(d *Deps) { d.TTL = ttl })
	c := tp.client(t, 3)
	ctx := context.Background()

	tests := []struct {
		key  string
		req  time.Duration
		want time.Duration
	}{
		{"long", time.Second, 20 * time.Second},
		{"short", 5 * time.Second, 5 * time.Second},
		{"capped", time.Second, time.Minute},
		{"none", 3 * time.Second, 3 * time.Second},
	}
	for _, tt := range tests {
		if ok, err := c.SetNX(ctx, tt.key, "tok", tt.req).Result(); err != nil || !ok {
			t.Fatalf("%s: SET NX = %v, %v", tt.key, ok, err)
		}
		if got := f.mr.TTL(tt.key); got != tt.want {
			t.Errorf("%s: lease = %v, want %v", tt.key, got, tt.want)
		}
	}

	// Extensions are raised the same way.
	touch := redis.NewScript(readTestScript(t, "redsync-v4.18.2/extend.lua"))
	if v, err := touch.Run(ctx, c, []string{"long"}, "tok", 1000).Int64(); err != nil || v != 1 {
		t.Fatalf("extend = %d, %v", v, err)
	}
	if got := f.mr.TTL("long"); got != 20*time.Second {
		t.Fatalf("extended lease = %v", got)
	}
	if v, err := touch.Run(ctx, c, []string{"short"}, "tok", 7000).Int64(); err != nil || v != 1 {
		t.Fatalf("extend = %d, %v", v, err)
	}
	if got := f.mr.TTL("short"); got != 7*time.Second {
		t.Fatalf("extended lease = %v", got)
	}
}

func TestFR08_LeaseProperty(t *testing.T) {
	srv, err := New(Config{MaxTTL: 10 * time.Second}, Deps{Dialer: NetDialer{}, Generations: newFakeGens(), TTL: fixedTTL{}})
	if err != nil {
		t.Fatal(err)
	}
	for req := time.Millisecond; req < time.Minute; req = req*3 + 7*time.Millisecond {
		for rec := time.Millisecond; rec < 2*time.Minute; rec = rec*5 + time.Millisecond {
			srv.deps.TTL = fixedTTL{"k": rec}
			got := srv.lease("k", req)
			if got < req {
				t.Fatalf("lease(%v, rec %v) = %v: decreased", req, rec, got)
			}
			if got > max(req, 10*time.Second) {
				t.Fatalf("lease(%v, rec %v) = %v: above cap", req, rec, got)
			}
		}
	}
}

func TestNFR06_AcquireRefusedWithoutGeneration(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	tp.gens.setFail(errors.New("postgres down"))
	c := tp.client(t, 3)
	ctx := context.Background()

	err := c.SetNX(ctx, "k", "tok", time.Second).Err()
	if err == nil || !strings.HasPrefix(err.Error(), contracts.RedisErrorTryAgain) {
		t.Fatalf("acquire without generation = %v", err)
	}
	if f.mr.Exists("k") {
		t.Fatal("lock set without generation")
	}
	if err := c.Set(ctx, "other", "1", 0).Err(); err != nil {
		t.Fatalf("plain command refused: %v", err)
	}

	tp.gens.setFail(nil)
	if ok, err := c.SetNX(ctx, "k", "tok", time.Second).Result(); err != nil || !ok {
		t.Fatalf("acquire after recovery = %v, %v", ok, err)
	}
}

func TestFR11_StaleMasterClosesSession(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	c := tp.client(t, 3)
	ctx := context.Background()
	if ok, err := c.SetNX(ctx, "k1", "tok", time.Second).Result(); err != nil || !ok {
		t.Fatal(ok, err)
	}

	// The gateway learns about a new master elsewhere (watcher, other
	// session); this connection still points at the old one.
	if _, err := tp.gens.Generation(ctx, "replid-b"); err != nil {
		t.Fatal(err)
	}
	err := c.SetNX(ctx, "k2", "tok", time.Second).Err()
	if err == nil || !strings.HasPrefix(err.Error(), contracts.RedisErrorTryAgain) {
		t.Fatalf("acquire on stale master = %v", err)
	}
	if f.mr.Exists("k2") {
		t.Fatal("lock set on a stale master")
	}

	// The node is promoted under the new replid: a fresh connection passes.
	f.replid.Store("replid-b")
	// The pooled connection may not have noticed the close yet; the first
	// attempt can fail with EOF, as it would against Redis.
	var ok bool
	for range 3 {
		if ok, err = c.SetNX(ctx, "k2", "tok", time.Second).Result(); err == nil {
			break
		}
	}
	if err != nil || !ok {
		t.Fatalf("acquire after reconnect = %v, %v", ok, err)
	}
	if got := holder(t, f, "k2")["gen"]; got != "2" {
		t.Fatalf("generation of new acquire = %s", got)
	}
}

func TestFR11_ReadonlyTriggersRecheck(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	// A raw connection: go-redis drops a connection after READONLY, and the
	// point here is what happens to the same session.
	conn, err := dial(tp.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	send := func(cmd string) string {
		t.Helper()
		if _, err := conn.Write([]byte(cmd + "\r\n")); err != nil {
			t.Fatal(err)
		}
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		return line
	}
	if got := send("SET a 1"); got != "+OK\r\n" {
		t.Fatalf("SET = %q", got)
	}
	infos := f.infos.Load()
	f.readonly.Store(true)
	f.role.Store("slave")
	if got := send("SET a 2"); !strings.HasPrefix(got, "-READONLY") {
		t.Fatalf("write on demoted master = %q", got)
	}
	if got := send("SET k tok NX PX 1000"); !strings.HasPrefix(got, "-"+contracts.RedisErrorTryAgain) {
		t.Fatalf("acquire after READONLY = %q", got)
	}
	if f.infos.Load() == infos {
		t.Fatal("master not re-checked after READONLY")
	}
	if _, err := r.ReadString('\n'); err == nil {
		t.Fatal("session to a demoted master left open")
	}
}

func TestFR02_BehindGenerationRefused(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	c := tp.client(t, 3)
	ctx := context.Background()
	// Another replica has already written a newer generation for the key.
	f.mr.HSet(contracts.LockKey("k").HolderKey(), "gen", "9")
	err := c.SetNX(ctx, "k", "tok", time.Second).Err()
	if err == nil || !strings.HasPrefix(err.Error(), contracts.RedisErrorTryAgain) {
		t.Fatalf("acquire behind = %v", err)
	}
	if f.mr.Exists("k") {
		t.Fatal("lock set by a lagging replica")
	}
	if n := len(tp.sink.ofType(contracts.EventLockAcquired)); n != 0 {
		t.Fatalf("%d acquire events", n)
	}
}

func TestPipelineOrderWithRewrites(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	c := tp.client(t, 3)
	ctx := context.Background()
	if err := c.Set(ctx, "a", "A", 0).Err(); err != nil {
		t.Fatal(err)
	}

	pipe := c.Pipeline()
	g1 := pipe.Get(ctx, "a")
	acq := pipe.SetNX(ctx, "lock", "tok", time.Second)
	unknown := pipe.EvalSha(ctx, "0123456789abcdef0123456789abcdef01234567", []string{"x"})
	busy := pipe.SetNX(ctx, "lock", "tok2", time.Second)
	g2 := pipe.Get(ctx, "a")
	_, _ = pipe.Exec(ctx)

	if g1.Val() != "A" || g2.Val() != "A" {
		t.Fatalf("GETs = %q %q", g1.Val(), g2.Val())
	}
	if !acq.Val() || busy.Val() {
		t.Fatalf("acquires = %v %v", acq.Val(), busy.Val())
	}
	if err := unknown.Err(); err == nil || !strings.HasPrefix(err.Error(), "NOSCRIPT") {
		t.Fatalf("unknown EVALSHA = %v", err)
	}
}

func TestAcquireInsideMulti(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	c := tp.client(t, 3)
	ctx := context.Background()
	if err := c.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}

	tx := c.TxPipeline()
	s1 := tx.Set(ctx, "before", "1", 0)
	acq := tx.SetNX(ctx, "lock", "tok", time.Second)
	busy := tx.SetNX(ctx, "lock", "tok2", time.Second)
	if _, err := tx.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		t.Fatal(err)
	}
	if s1.Val() != "OK" || !acq.Val() || busy.Val() {
		t.Fatalf("tx results = %q %v %v", s1.Val(), acq.Val(), busy.Val())
	}
	if got := holder(t, f, "lock")["cnt"]; got != "1" {
		t.Fatalf("cnt = %s", got)
	}

	// An unknown EVALSHA inside MULTI spoils the transaction.
	tx = c.TxPipeline()
	tx.Set(ctx, "x", "1", 0)
	tx.EvalSha(ctx, "0123456789abcdef0123456789abcdef01234567", []string{"x"})
	// miniredis does not abort the transaction on an unknown command as
	// Redis does; TestRefusedCommandAbortsMulti checks that against Redis.
	if _, err := tx.Exec(ctx); err == nil {
		t.Fatal("refused command reported no error")
	}
}

func TestClientAuth(t *testing.T) {
	f := newFakeMaster(t)
	f.mr.RequireUserAuth("rubicon_gateway", "upstream-secret")
	tp := startProxy(t, f.Addr(), Config{
		ClientAuth:   Credentials{Username: "billing", Password: "client-secret"},
		UpstreamAuth: Credentials{Username: "rubicon_gateway", Password: "upstream-secret"},
	}, nil)
	ctx := context.Background()

	anon := tp.client(t, 2)
	if err := anon.Get(ctx, "a").Err(); err == nil || !strings.HasPrefix(err.Error(), "NOAUTH") {
		t.Fatalf("unauthenticated GET = %v", err)
	}
	wrong := redis.NewClient(&redis.Options{Addr: tp.addr, Protocol: 2, Username: "billing", Password: "nope", MaxRetries: -1})
	defer wrong.Close()
	if err := wrong.Ping(ctx).Err(); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Fatalf("wrong password = %v", err)
	}
	for _, proto := range []int{2, 3} {
		ok := redis.NewClient(&redis.Options{Addr: tp.addr, Protocol: proto, Username: "billing", Password: "client-secret", MaxRetries: -1})
		if err := ok.Set(ctx, "a", "1", 0).Err(); err != nil {
			t.Fatalf("proto %d authenticated SET = %v", proto, err)
		}
		_ = ok.Close()
	}
	// The service credentials do not work against Redis itself.
	direct := redis.NewClient(&redis.Options{Addr: f.mr.Addr(), Username: "billing", Password: "client-secret", MaxRetries: -1})
	defer direct.Close()
	if err := direct.Ping(ctx).Err(); err == nil {
		t.Fatal("service credentials accepted by Redis")
	}
}

func TestUpstreamAuthFailure(t *testing.T) {
	f := newFakeMaster(t)
	f.mr.RequireUserAuth("rubicon_gateway", "upstream-secret")
	tp := startProxy(t, f.Addr(), Config{UpstreamAuth: Credentials{Username: "rubicon_gateway", Password: "bad"}}, nil)
	c := tp.client(t, 2)
	if err := c.Ping(context.Background()).Err(); err == nil {
		t.Fatal("session served with failed upstream auth")
	}
}

func TestSubscribePassthrough(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	ctx := context.Background()
	for _, proto := range []int{2, 3} {
		sub := tp.client(t, proto)
		channel := fmt.Sprintf("news-%d", proto)
		ps := sub.Subscribe(ctx, channel)
		if _, err := ps.Receive(ctx); err != nil {
			t.Fatal(err)
		}
		if n := f.mr.Publish(channel, "hello"); n != 1 {
			t.Fatalf("proto %d: %d subscribers", proto, n)
		}
		msg, err := ps.ReceiveMessage(ctx)
		if err != nil || msg.Payload != "hello" {
			t.Fatalf("proto %d: message = %v, %v", proto, msg, err)
		}
		_ = ps.Close()
	}
}

func TestMaxConnections(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{MaxConnections: 1}, nil)
	first, err := dial(tp.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := first.Write([]byte("PING\r\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(first).ReadString('\n')
	if err != nil || line != "+PONG\r\n" {
		t.Fatalf("first = %q, %v", line, err)
	}
	second, err := dial(tp.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	line, _ = bufio.NewReader(second).ReadString('\n')
	if !strings.Contains(line, "max number of clients") {
		t.Fatalf("second = %q", line)
	}
}

func TestUpstreamUnavailable(t *testing.T) {
	ln, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	tp := startProxy(t, addr, Config{}, nil)
	c := tp.client(t, 2)
	if err := c.Ping(context.Background()).Err(); err == nil {
		t.Fatal("PING succeeded without Redis")
	}
	if tp.health.ok.Load() != -1 {
		t.Fatal("Redis not reported unavailable")
	}
}

func TestProtocolErrorClosesSession(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	conn, err := dial(tp.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("*1\r\n:1\r\n")); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "-ERR Protocol error") {
		t.Fatalf("reply = %q, %v", line, err)
	}
	if _, err := r.ReadString('\n'); err == nil {
		t.Fatal("session left open after protocol error")
	}
}

func TestScriptFlushFallsBackToEval(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{}, nil)
	c := tp.client(t, 3)
	ctx := context.Background()
	if err := c.ScriptFlush(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.SetNX(ctx, "k", "tok", time.Second).Result(); err != nil || !ok {
		t.Fatalf("acquire after SCRIPT FLUSH = %v, %v", ok, err)
	}
	exists, err := c.ScriptExists(ctx, lockproto.SHA1Hex([]byte(scriptSetNX))).Result()
	if err != nil || !exists[0] {
		t.Fatalf("script not reloaded: %v, %v", exists, err)
	}
}

func TestIdleTimeout(t *testing.T) {
	f := newFakeMaster(t)
	tp := startProxy(t, f.Addr(), Config{IdleTimeout: 100 * time.Millisecond}, nil)
	conn, err := dial(tp.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle session not closed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for tp.srv.Sessions() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := tp.srv.Sessions(); n != 0 {
		t.Fatalf("%d sessions left", n)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{}, Deps{Generations: newFakeGens()}); err == nil {
		t.Fatal("New without Dialer")
	}
	if _, err := New(Config{}, Deps{Dialer: NetDialer{}}); err == nil {
		t.Fatal("New without Generations")
	}
}
