//go:build integration

package redisproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/generation"
)

func withTracker(store generation.Store, sk *sink) func(*Deps) {
	return func(d *Deps) {
		d.Generations = generation.NewTracker(store, generation.TrackerOptions{Journal: sk})
	}
}

func directClient(t *testing.T, addr string, proto int) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: addr, Protocol: proto, MaxRetries: -1, DisableIdentity: true})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// lockSession runs the same lock traffic redsync and Redisson produce and
// renders every reply as text, so that a run through the proxy can be
// compared with a run against Redis directly.
func lockSession(t *testing.T, c *redis.Client, prefix string) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	rec := func(name string, v any, err error) {
		out = append(out, fmt.Sprintf("%s=%v err=%v", name, v, err))
	}

	rs := redsync.New(goredis.NewPool(c))
	m := rs.NewMutex(prefix+"redsync", redsync.WithExpiry(5*time.Second), redsync.WithTries(1), redsync.WithValue("tok-a"))
	rec("redsync.lock", nil, m.LockContext(ctx))
	err := rs.NewMutex(prefix+"redsync", redsync.WithTries(1), redsync.WithValue("tok-b")).LockContext(ctx)
	rec("redsync.lock.busy", err != nil, nil)
	ok, err := m.ExtendContext(ctx)
	rec("redsync.extend", ok, err)
	ok, err = m.UnlockContext(ctx)
	rec("redsync.unlock", ok, err)
	ok, err = m.UnlockContext(ctx)
	rec("redsync.unlock.again", fmt.Sprint(ok, err != nil), nil)

	for _, dir := range []string{"redisson-3.17.7", "redisson-4.x"} {
		key := prefix + dir
		lock := redis.NewScript(readTestScript(t, dir+"/lock.lua"))
		rec(dir+".lock", nil, lock.Run(ctx, c, []string{key}, 30000, "u:1").Err())
		rec(dir+".reenter", nil, lock.Run(ctx, c, []string{key}, 30000, "u:1").Err())
		pttl, err := lock.Run(ctx, c, []string{key}, 30000, "u:2").Int64()
		rec(dir+".busy", pttl > 0 && pttl <= 30000, err)
		ch := "redisson_lock__channel:{" + key + "}"
		if dir == "redisson-3.17.7" {
			unlock := redis.NewScript(readTestScript(t, dir+"/unlock.lua"))
			n, err := redis.NewScript(readTestScript(t, dir+"/renew.lua")).Run(ctx, c, []string{key}, 30000, "u:1").Int64()
			rec(dir+".renew", n, err)
			for i := range 3 {
				v, err := unlock.Run(ctx, c, []string{key, ch}, 0, 30000, "u:1").Result()
				rec(dir+".unlock"+strconv.Itoa(i), v, err)
			}
		} else {
			unlock := redis.NewScript(readTestScript(t, dir+"/unlock.lua"))
			n, err := redis.NewScript(readTestScript(t, dir+"/renew_batch.lua")).Run(ctx, c, []string{key}, 30000, "u:1").Int64Slice()
			rec(dir+".renew", n, err)
			for i := range 3 {
				latch := "redisson_unlock_latch:{" + key + "}:" + strconv.Itoa(i)
				v, err := unlock.Run(ctx, c, []string{key, ch, latch}, 0, 30000, "u:1", "PUBLISH", 5000).Result()
				rec(dir+".unlock"+strconv.Itoa(i), v, err)
			}
		}
	}

	rec("set", nil, c.Set(ctx, prefix+"plain", "v", 0).Err())
	v, err := c.Get(ctx, prefix+"plain").Result()
	rec("get", v, err)
	_, err = c.Get(ctx, prefix+"missing").Result()
	rec("get.missing", nil, err)
	n, err := c.HIncrBy(ctx, prefix+"h", "f", 3).Result()
	rec("hincrby", n, err)
	pipe := c.Pipeline()
	a := pipe.Incr(ctx, prefix+"n")
	b := pipe.SetNX(ctx, prefix+"pipelock", "t", time.Second)
	d := pipe.SetNX(ctx, prefix+"pipelock", "t2", time.Second)
	_, err = pipe.Exec(ctx)
	rec("pipeline", fmt.Sprint(a.Val(), b.Val(), d.Val()), err)
	tx := c.TxPipeline()
	tx.Set(ctx, prefix+"tx", "1", 0)
	txl := tx.SetNX(ctx, prefix+"txlock", "t", time.Second)
	_, err = tx.Exec(ctx)
	rec("multi", txl.Val(), err)
	r, err := c.Eval(ctx, "return {KEYS[1], ARGV[1], 3}", []string{"k"}, "a").Result()
	rec("eval.other", r, err)
	return out
}

func TestFR01_ProxyMatchesDirect(t *testing.T) {
	ctx := context.Background()
	node := startRedis(ctx, t, "")
	for _, proto := range []int{2, 3} {
		t.Run("resp"+strconv.Itoa(proto), func(t *testing.T) {
			sk := &sink{}
			tp := startProxy(t, node.Addr, Config{}, withTracker(&memStore{}, sk))
			prefix := "p" + strconv.Itoa(proto) + ":"
			direct := lockSession(t, directClient(t, node.Addr, proto), "direct:"+prefix)
			proxied := lockSession(t, tp.client(t, proto), "proxy:"+prefix)
			if len(direct) != len(proxied) {
				t.Fatalf("%d direct replies, %d through the proxy", len(direct), len(proxied))
			}
			for i := range direct {
				if direct[i] != proxied[i] {
					t.Errorf("reply %d differs:\n direct: %s\n proxy:  %s", i, direct[i], proxied[i])
				}
			}
			// Every recognized call is in the journal.
			if n := len(tp.sink.ofType(contracts.EventLockAcquired)); n != 5 {
				t.Errorf("%d lock_acquired events, want 5", n)
			}
			if n := len(tp.sink.ofType(contracts.EventLockReleased)); n != 3 {
				t.Errorf("%d lock_released events, want 3", n)
			}
			if n := len(tp.sink.ofType(contracts.EventLockExtended)); n != 3 {
				t.Errorf("%d lock_extended events, want 3", n)
			}
		})
	}
}

func TestFR02_ThousandAcquiresThroughRestartingProxies(t *testing.T) {
	ctx := context.Background()
	node := startRedis(ctx, t, "")
	store := &memStore{}
	direct := directClient(t, node.Addr, 2)
	release := redis.NewScript(readTestScript(t, "redsync-v4.18.2/release.lua"))

	type replica struct {
		tp *testProxy
		c  *redis.Client
	}
	start := func() replica {
		tp := startProxy(t, node.Addr, Config{}, withTracker(store, &sink{}))
		return replica{tp: tp, c: tp.client(t, 3)}
	}
	replicas := []replica{start(), start(), start()}
	const key = "lock:{fr02}"
	var last contracts.Epoch
	for i := range 1000 {
		if i%97 == 0 && i > 0 {
			j := (i / 97) % len(replicas)
			_ = replicas[j].c.Close()
			replicas[j] = start()
		}
		r := replicas[i%len(replicas)]
		tok := "tok-" + strconv.Itoa(i)
		if ok, err := r.c.SetNX(ctx, key, tok, 10*time.Second).Result(); err != nil || !ok {
			t.Fatalf("acquire %d = %v, %v", i, ok, err)
		}
		h, err := direct.HMGet(ctx, contracts.LockKey(key).HolderKey(), "gen", "cnt").Result()
		if err != nil {
			t.Fatal(err)
		}
		e, err := contracts.ParseEpoch(fmt.Sprint(h[0]) + ":" + fmt.Sprint(h[1]))
		if err != nil {
			t.Fatal(err)
		}
		if e.Compare(last) <= 0 {
			t.Fatalf("acquire %d: epoch %v after %v", i, e, last)
		}
		last = e
		if err := release.Run(ctx, r.c, []string{key}, tok).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if last.Counter != 1000 {
		t.Fatalf("final epoch %v, want counter 1000", last)
	}
}

func TestFR08_PXOnlyIncreases(t *testing.T) {
	ctx := context.Background()
	node := startRedis(ctx, t, "")
	ttl := fixedTTL{"lock:long": 30 * time.Second, "lock:short": 50 * time.Millisecond}
	tp := startProxy(t, node.Addr, Config{}, func(d *Deps) {
		withTracker(&memStore{}, &sink{})(d)
		d.TTL = ttl
	})
	c := tp.client(t, 3)
	direct := directClient(t, node.Addr, 3)
	for key, want := range map[string]time.Duration{"lock:long": 30 * time.Second, "lock:short": 4 * time.Second, "lock:none": 4 * time.Second} {
		if ok, err := c.SetNX(ctx, key, "t", 4*time.Second).Result(); err != nil || !ok {
			t.Fatalf("%s: %v %v", key, ok, err)
		}
		got, err := direct.PTTL(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if got > want || got < want-time.Second {
			t.Errorf("%s: PTTL %v, want about %v", key, got, want)
		}
	}
}

func TestRefusedCommandAbortsMulti(t *testing.T) {
	ctx := context.Background()
	node := startRedis(ctx, t, "")
	tp := startProxy(t, node.Addr, Config{}, withTracker(&memStore{}, &sink{}))
	c := tp.client(t, 2)
	tx := c.TxPipeline()
	tx.Set(ctx, "x", "1", 0)
	tx.EvalSha(ctx, "0123456789abcdef0123456789abcdef01234567", []string{"x"})
	_, err := tx.Exec(ctx)
	if err == nil || !strings.Contains(err.Error(), "EXECABORT") {
		t.Fatalf("EXEC = %v, want EXECABORT", err)
	}
	if n, _ := directClient(t, node.Addr, 2).Exists(ctx, "x").Result(); n != 0 {
		t.Fatal("aborted transaction applied")
	}
}

func TestFR13_GatewayCredentials(t *testing.T) {
	ctx := context.Background()
	node := startRedis(ctx, t, "")
	admin := directClient(t, node.Addr, 2)
	if err := admin.Do(ctx, "ACL", "SETUSER", "rubicon_gateway", "on", ">gw-secret", "~*", "&*", "+@all").Err(); err != nil {
		t.Fatal(err)
	}
	if err := admin.Do(ctx, "ACL", "SETUSER", "default", "resetpass", ">admin-secret").Err(); err != nil {
		t.Fatal(err)
	}
	tp := startProxy(t, node.Addr, Config{
		ClientAuth:   Credentials{Username: "billing", Password: "svc-secret"},
		UpstreamAuth: Credentials{Username: "rubicon_gateway", Password: "gw-secret"},
	}, withTracker(&memStore{}, &sink{}))

	c := redis.NewClient(&redis.Options{Addr: tp.addr, Username: "billing", Password: "svc-secret", MaxRetries: -1})
	defer c.Close()
	if ok, err := c.SetNX(ctx, "lock:a", "t", time.Second).Result(); err != nil || !ok {
		t.Fatalf("acquire = %v, %v", ok, err)
	}
	// RESET logs the upstream connection out; the gateway logs it back in
	// and the client has to authenticate again.
	conn := c.Conn()
	defer conn.Close()
	if err := conn.Do(ctx, "RESET").Err(); err != nil {
		t.Fatal(err)
	}
	if err := conn.Get(ctx, "lock:a").Err(); err == nil || !strings.HasPrefix(err.Error(), "NOAUTH") {
		t.Fatalf("GET after RESET = %v", err)
	}
	if err := conn.Do(ctx, "AUTH", "billing", "svc-secret").Err(); err != nil {
		t.Fatal(err)
	}
	if v, err := conn.Get(ctx, "lock:a").Result(); err != nil || v != "t" {
		t.Fatalf("GET after re-auth = %q, %v", v, err)
	}

	for _, cred := range [][2]string{{"billing", "svc-secret"}, {"", ""}} {
		d := redis.NewClient(&redis.Options{Addr: node.Addr, Username: cred[0], Password: cred[1], MaxRetries: -1})
		if err := d.Ping(ctx).Err(); err == nil {
			t.Errorf("direct connection as %q accepted", cred[0])
		}
		_ = d.Close()
	}
}

func toxiproxy(ctx context.Context, t *testing.T, api, method, path string, body any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+api+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		t.Fatalf("toxiproxy %s %s: %s", method, path, res.Status)
	}
}

func TestNFR06_RedisCutByToxiproxy(t *testing.T) {
	ctx := context.Background()
	netName := newNetwork(ctx, t)
	redisC := startContainer(ctx, t, testcontainers.ContainerRequest{
		Image:          redisImage,
		Networks:       []string{netName},
		NetworkAliases: map[string][]string{netName: {"redis"}},
		WaitingFor:     wait.ForLog("Ready to accept connections"),
	})
	_ = redisC
	tox := startContainer(ctx, t, testcontainers.ContainerRequest{
		Image:        "ghcr.io/shopify/toxiproxy:2.12.0",
		ExposedPorts: []string{"8474/tcp", "8666/tcp"},
		Networks:     []string{netName},
		WaitingFor:   wait.ForHTTP("/version").WithPort("8474/tcp"),
	})
	api := endpoint(ctx, t, tox, "8474/tcp")
	toxiproxy(ctx, t, api, http.MethodPost, "/proxies", map[string]any{"name": "redis", "listen": "0.0.0.0:8666", "upstream": "redis:6379", "enabled": true})
	redisAddr := endpoint(ctx, t, tox, "8666/tcp")

	tp := startProxy(t, redisAddr, Config{UpstreamTimeout: time.Second}, withTracker(&memStore{}, &sink{}))
	c := tp.client(t, 3)
	if ok, err := c.SetNX(ctx, "lock:a", "t", 10*time.Second).Result(); err != nil || !ok {
		t.Fatalf("acquire = %v, %v", ok, err)
	}
	if tp.health.ok.Load() != 1 {
		t.Fatal("health not available")
	}

	toxiproxy(ctx, t, api, http.MethodPost, "/proxies/redis", map[string]any{"enabled": false})
	if err := c.SetNX(ctx, "lock:b", "t", time.Second).Err(); err == nil {
		t.Fatal("acquire succeeded while Redis is cut off")
	}
	if err := c.Get(ctx, "lock:a").Err(); err == nil {
		t.Fatal("GET succeeded while Redis is cut off")
	}
	waitUntil(t, 10*time.Second, func() bool { return tp.health.ok.Load() == -1 })

	toxiproxy(ctx, t, api, http.MethodPost, "/proxies/redis", map[string]any{"enabled": true})
	waitUntil(t, 10*time.Second, func() bool { return c.Get(ctx, "lock:a").Err() == nil })
	if tp.health.ok.Load() != 1 {
		t.Fatal("health not restored")
	}
	if ok, err := c.SetNX(ctx, "lock:b", "t", time.Second).Result(); err != nil || !ok {
		t.Fatalf("acquire after restore = %v, %v", ok, err)
	}
}

func waitUntil(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestFR11_SentinelFailoverUnderLoad(t *testing.T) {
	ctx := context.Background()
	netName := newNetwork(ctx, t)
	master := startRedis(ctx, t, netName)
	replica := startRedis(ctx, t, netName, "--replicaof", master.IP, "6379")
	sentinelC := startContainer(ctx, t, testcontainers.ContainerRequest{
		Image:        redisImage,
		ExposedPorts: []string{"26379/tcp"},
		Networks:     []string{netName},
		Files: []testcontainers.ContainerFile{{
			Reader: strings.NewReader(sentinelConf(master.IP)), ContainerFilePath: "/data/sentinel.conf", FileMode: 0o666,
		}},
		Cmd:        []string{"redis-sentinel", "/data/sentinel.conf"},
		WaitingFor: wait.ForLog("+monitor master mymaster"),
	})
	sentinelAddr := endpoint(ctx, t, sentinelC, "26379/tcp")
	amap := &addrMap{}
	amap.add(net.JoinHostPort(master.IP, "6379"), master.Addr)
	amap.add(net.JoinHostPort(replica.IP, "6379"), replica.Addr)

	sentinel := redis.NewSentinelClient(&redis.Options{Addr: sentinelAddr})
	defer sentinel.Close()
	waitUntil(t, 30*time.Second, func() bool {
		r, err := sentinel.Replicas(ctx, "mymaster").Result()
		return err == nil && len(r) == 1 && r[0]["master-link-status"] == "ok"
	})

	sk := &sink{}
	store := &memStore{}
	tracker := generation.NewTracker(store, generation.TrackerOptions{Journal: sk})
	var switchedAt atomic.Int64
	tracker.OnChange(func(s generation.State) {
		if s.Generation == 2 {
			switchedAt.Store(time.Now().UnixNano())
		}
	})
	var d net.Dialer
	failover := redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName:    "mymaster",
		SentinelAddrs: []string{sentinelAddr},
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, amap.get(addr))
		},
	})
	defer failover.Close()
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	w := &generation.Watcher{Master: failover, Sentinel: sentinel, Tracker: tracker, Interval: 200 * time.Millisecond}
	go w.Run(watchCtx)

	dialer := &SentinelDialer{Sentinels: []string{sentinelAddr}, MasterName: "mymaster", Timeout: time.Second, AddrMap: amap.get}
	defer dialer.Close()
	tp := startProxy(t, "", Config{UpstreamTimeout: 2 * time.Second}, func(deps *Deps) {
		deps.Dialer = dialer
		deps.Generations = tracker
		deps.Journal = sk
	})
	tp.sink = sk

	loadCtx, stopLoad := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var tryAgain, connErrs atomic.Int64
	release := redis.NewScript(readTestScript(t, "redsync-v4.18.2/release.lua"))
	for wk := range 4 {
		wg.Go(func() {
			c := redis.NewClient(&redis.Options{Addr: tp.addr, MaxRetries: -1, DisableIdentity: true})
			defer c.Close()
			key := "lock:fo:" + strconv.Itoa(wk)
			for i := 0; loadCtx.Err() == nil; i++ {
				tok := strconv.Itoa(i)
				ok, err := c.SetNX(loadCtx, key, tok, 2*time.Second).Result()
				switch {
				case err != nil && strings.HasPrefix(err.Error(), contracts.RedisErrorTryAgain):
					tryAgain.Add(1)
				case err != nil:
					connErrs.Add(1)
					time.Sleep(20 * time.Millisecond)
				case ok:
					_ = release.Run(loadCtx, c, []string{key}, tok).Err()
				}
			}
		})
	}

	countGen := func(g int64) int {
		n := 0
		for _, e := range sk.ofType(contracts.EventLockAcquired) {
			if e.Epoch.Generation == g {
				n++
			}
		}
		return n
	}
	waitUntil(t, 30*time.Second, func() bool { return countGen(1) >= 50 })
	if err := sentinel.Failover(ctx, "mymaster").Err(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 60*time.Second, func() bool { return countGen(2) >= 50 })
	stopLoad()
	wg.Wait()

	evs := sk.ofType(contracts.EventLockAcquired)
	switched := time.Unix(0, switchedAt.Load())
	if switchedAt.Load() == 0 {
		t.Fatal("generation change not observed")
	}
	maxBefore := map[contracts.LockKey]contracts.Epoch{}
	for _, e := range evs {
		if e.Epoch.Generation == 1 && e.Epoch.Compare(maxBefore[e.LockKey]) > 0 {
			maxBefore[e.LockKey] = e.Epoch
		}
	}
	for _, e := range evs {
		if e.Epoch.Generation >= 2 && e.Epoch.Compare(maxBefore[e.LockKey]) <= 0 {
			t.Errorf("%s: epoch %v after failover not above %v", e.LockKey, e.Epoch, maxBefore[e.LockKey])
		}
		// Acquires already running on the old master when it was demoted
		// may finish shortly after the switch; later ones must not.
		if e.Epoch.Generation == 1 && e.TS.After(switched.Add(2*time.Second)) {
			t.Errorf("%s: acquire with old generation %v at %v, switch at %v", e.LockKey, e.Epoch, e.TS, switched)
		}
	}
	gens := sk.ofType(contracts.EventGenerationChanged)
	if len(gens) < 2 {
		t.Fatalf("%d generation_changed events", len(gens))
	}
	t.Logf("acquires gen1=%d gen2=%d tryagain=%d connection errors=%d", countGen(1), countGen(2), tryAgain.Load(), connErrs.Load())
	if r, err := sentinel.GetMasterAddrByName(ctx, "mymaster").Result(); err != nil || r[0] != replica.IP {
		t.Fatalf("master after failover = %v, %v", r, err)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("unexpected cancel")
	}
}
