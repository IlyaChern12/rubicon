//go:build integration

package redisproxy

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/generation"
)

// switchDialer dials the node currently taken for the master.
type switchDialer struct{ addr atomic.Pointer[string] }

func (d *switchDialer) set(addr string) { d.addr.Store(&addr) }

func (d *switchDialer) DialMaster(ctx context.Context) (net.Conn, error) {
	return NetDialer{Addr: *d.addr.Load(), Timeout: time.Second}.DialMaster(ctx)
}

// failoverStand is a master with a replica behind a proxy. split promotes
// the replica while the proxy still talks to the old master, the moment
// when confirmed releases get lost; switchOver completes the failover.
type failoverStand struct {
	oldMaster, newMaster *redis.Client
	tp                   *testProxy
	tracker              *generation.Tracker
	dialer               *switchDialer
	log                  *ReleaseLog
	newAddr              string
}

func newFailoverStand(t *testing.T, window time.Duration) *failoverStand {
	t.Helper()
	ctx := context.Background()
	netName := newNetwork(ctx, t)
	m := startRedis(ctx, t, netName)
	r := startRedis(ctx, t, netName, "--replicaof", m.IP, "6379")
	s := &failoverStand{
		oldMaster: directClient(t, m.Addr, 2), newMaster: directClient(t, r.Addr, 2),
		dialer: &switchDialer{}, newAddr: r.Addr,
	}
	s.dialer.set(m.Addr)
	s.tracker = generation.NewTracker(&memStore{}, generation.TrackerOptions{})
	log, err := NewReleaseLog(window, s.tracker, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.log = log
	s.tp = startProxy(t, "", Config{}, func(d *Deps) {
		d.Dialer, d.Generations, d.Releases = s.dialer, s.tracker, log
	})
	cache := s.tp.cache
	s.tracker.OnChange(func(generation.State) { cache.Clear() })
	waitUntil(t, 30*time.Second, func() bool {
		_, err := s.oldMaster.Wait(ctx, 1, time.Second).Result()
		role, _ := generation.ParseReplication(s.newMaster.Info(ctx, "replication").Val())
		return err == nil && role == "slave" && s.oldMaster.Wait(ctx, 1, time.Second).Val() == 1
	})
	return s
}

func (s *failoverStand) split(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	// The locks taken so far have reached the replica.
	if err := s.oldMaster.Set(ctx, "sync", 1, 0).Err(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool { return s.newMaster.Exists(ctx, "sync").Val() == 1 })
	if err := s.newMaster.Do(ctx, "REPLICAOF", "NO", "ONE").Err(); err != nil {
		t.Fatal(err)
	}
}

func (s *failoverStand) switchOver(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s.dialer.set(s.newAddr)
	_, replid := generation.ParseReplication(s.newMaster.Info(ctx, "replication").Val())
	gen, err := s.tracker.Generation(ctx, replid)
	if err != nil || gen != 2 {
		t.Fatalf("generation %d: %v", gen, err)
	}
}

// TestReleaseReplayKeepsReleases: replays after one failover do not forget
// what the next one will need.
func TestReleaseReplayKeepsReleases(t *testing.T) {
	s := newFailoverStand(t, time.Minute)
	ctx := context.Background()
	c := s.tp.client(t, 2)
	if err := c.SetNX(ctx, "lock:k", "a", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	s.split(t)
	if err := redis.NewScript(readTestScript(t, "redsync-v4.18.2/release.lua")).Run(ctx, c, []string{"lock:k"}, "a").Err(); err != nil {
		t.Fatal(err)
	}
	// A replay still running since an earlier failover, on the old master.
	if n, err := s.log.Replay(ctx, s.oldMaster); n != 0 || err != nil {
		t.Fatalf("replay on the old master: %d %v", n, err)
	}
	s.switchOver(t)
	s.replay(t, 1)
	if n := s.newMaster.Exists(ctx, "lock:k").Val(); n != 0 {
		t.Error("the lost release was not completed")
	}
}

func (s *failoverStand) replay(t *testing.T, want int) {
	t.Helper()
	n, err := s.log.Replay(context.Background(), s.newMaster)
	if err != nil || n != want {
		t.Fatalf("replayed %d, want %d: %v", n, want, err)
	}
}

func TestReleaseReplayRedsync(t *testing.T) {
	s := newFailoverStand(t, time.Minute)
	ctx := context.Background()
	c := s.tp.client(t, 2)
	release := redis.NewScript(readTestScript(t, "redsync-v4.18.2/release.lua"))
	lock := func(c *redis.Client, key, token string) {
		t.Helper()
		if ok, err := c.SetNX(ctx, key, token, time.Minute).Result(); err != nil || !ok {
			t.Fatalf("lock %s: %v %v", key, ok, err)
		}
	}
	lock(c, "lock:lost", "a")
	lock(c, "lock:live", "b")
	lock(c, "lock:taken", "c")
	s.split(t)
	for key, token := range map[string]string{"lock:lost": "a", "lock:taken": "c"} {
		if n, err := release.Run(ctx, c, []string{key}, token).Int(); err != nil || n != 1 {
			t.Fatalf("release %s: %d %v", key, n, err)
		}
	}
	// Later locks of the old master do not hide the release that matters.
	lock(c, "lock:lost", "a2")
	if err := release.Run(ctx, c, []string{"lock:lost"}, "a2").Err(); err != nil {
		t.Fatal(err)
	}
	if n, err := s.log.Replay(ctx, s.newMaster); n != 0 || err == nil {
		t.Fatalf("replay before the gateway knows the new master: %d %v", n, err)
	}
	s.switchOver(t)

	// lock:taken expired on the new master and has a new owner.
	s.newMaster.Del(ctx, "lock:taken")
	c2 := s.tp.client(t, 2)
	lock(c2, "lock:taken", "d")

	s.replay(t, 1)
	if n := s.newMaster.Exists(ctx, "lock:lost").Val(); n != 0 {
		t.Error("the lost release was not completed")
	}
	if v := s.newMaster.Get(ctx, "lock:live").Val(); v != "b" {
		t.Errorf("a lock still held is gone: %q", v)
	}
	if v := s.newMaster.Get(ctx, "lock:taken").Val(); v != "d" {
		t.Errorf("the lock of a new owner is gone: %q", v)
	}
	lock(c2, "lock:lost", "e")
	s.replay(t, 0)
}

func TestReleaseReplayRedisson(t *testing.T) {
	for _, reenter := range []bool{false, true} {
		name := map[bool]string{false: "lost", true: "reentered"}[reenter]
		t.Run(name, func(t *testing.T) {
			s := newFailoverStand(t, time.Minute)
			ctx := context.Background()
			const key, ch = "lock:rlock", "redisson_lock__channel:{lock:rlock}"
			lock := redis.NewScript(readTestScript(t, "redisson-4.x/lock.lua"))
			unlock := redis.NewScript(readTestScript(t, "redisson-4.x/unlock.lua"))
			run := func(c *redis.Client, latch string) (int, error) {
				return unlock.Run(ctx, c, []string{key, ch, latch}, 0, 30000, "u:1", "PUBLISH", 5000).Int()
			}
			c := s.tp.client(t, 2)
			if err := lock.Run(ctx, c, []string{key}, 60000, "u:1").Err(); err != redis.Nil { //nolint:errorlint // redis.Nil is returned as is
				t.Fatal(err)
			}
			s.split(t)
			if n, err := run(c, "redisson_unlock_latch:{lock:rlock}:1"); err != nil || n != 1 {
				t.Fatalf("unlock: %d %v", n, err)
			}
			s.switchOver(t)

			c2 := s.tp.client(t, 2)
			if reenter {
				// The thread locks again and re-enters its stale lock.
				if err := lock.Run(ctx, c2, []string{key}, 60000, "u:1").Err(); err != redis.Nil { //nolint:errorlint // as above
					t.Fatal(err)
				}
			}
			sub := s.newMaster.Subscribe(ctx, ch)
			defer sub.Close()
			if _, err := sub.Receive(ctx); err != nil {
				t.Fatal(err)
			}
			s.replay(t, 1)
			if !reenter {
				if n := s.newMaster.Exists(ctx, key).Val(); n != 0 {
					t.Fatal("the lost release was not completed")
				}
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if msg, err := sub.ReceiveMessage(rctx); err != nil || msg.Payload != "0" {
					t.Fatalf("waiters were not woken up: %v %v", msg, err)
				}
				return
			}
			if n := s.newMaster.HGet(ctx, key, "u:1").Val(); n != "1" {
				t.Fatalf("hold count %q, want 1: the thread still holds the lock", n)
			}
			s.replay(t, 0)
			if n, err := run(c2, "redisson_unlock_latch:{lock:rlock}:2"); err != nil || n != 1 {
				t.Fatalf("the thread's own unlock must free the lock: %d %v", n, err)
			}
		})
	}
}

// TestReleaseReplayRuns checks the background loop end to end, including a
// release confirmed by the old master after the generation has changed.
func TestReleaseReplayRuns(t *testing.T) {
	s := newFailoverStand(t, 10*time.Second)
	ctx := context.Background()
	s.tracker.OnChange(func(generation.State) { s.log.Notify() })
	go s.log.Run(t.Context(), s.newMaster)
	c := s.tp.client(t, 2)
	release := redis.NewScript(readTestScript(t, "redsync-v4.18.2/release.lua"))
	for _, k := range []string{"lock:early", "lock:late"} {
		if err := c.SetNX(ctx, k, k, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	s.split(t)
	if err := release.Run(ctx, c, []string{"lock:early"}, "lock:early").Err(); err != nil {
		t.Fatal(err)
	}
	s.switchOver(t)
	time.Sleep(time.Second)
	if err := release.Run(ctx, c, []string{"lock:late"}, "lock:late").Err(); err != nil {
		t.Fatal(err)
	}
	if e := s.tp.sink.ofType(contracts.EventLockReleased); len(e) != 2 {
		t.Fatalf("%d releases confirmed", len(e))
	}
	waitUntil(t, 5*time.Second, func() bool { return s.newMaster.Exists(ctx, "lock:early", "lock:late").Val() == 0 })
}
