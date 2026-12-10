package generation

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type fakeInfo struct {
	mu     sync.Mutex
	role   string
	replid string
	err    error
	calls  atomic.Int64
}

func (f *fakeInfo) set(role, replid string, err error) {
	f.mu.Lock()
	f.role, f.replid, f.err = role, replid, err
	f.mu.Unlock()
}

func (f *fakeInfo) Info(ctx context.Context, _ ...string) *redis.StringCmd {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewStringCmd(ctx, "info", "replication")
	if f.err != nil {
		cmd.SetErr(f.err)
	} else {
		cmd.SetVal(fmt.Sprintf("# Replication\r\nrole:%s\r\nmaster_replid:%s\r\n", f.role, f.replid))
	}
	return cmd
}

type health struct{ v atomic.Int32 }

func (h *health) SetRedisAvailable(ok bool) {
	if ok {
		h.v.Store(1)
	} else {
		h.v.Store(-1)
	}
}

func TestFR11_WatcherPoll(t *testing.T) {
	info := &fakeInfo{}
	info.set("master", "r1", nil)
	h := &health{}
	tr := NewTracker(newMemStore(), TrackerOptions{})
	w := &Watcher{Master: info, Tracker: tr, Health: h}
	ctx := context.Background()

	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if r, g := tr.Current(); r != "r1" || g != 1 || h.v.Load() != 1 {
		t.Fatalf("after poll: %q %d health %d", r, g, h.v.Load())
	}
	info.set("slave", "r1", nil)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	info.set("master", "r2", nil)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, g := tr.Current(); g != 2 {
		t.Fatalf("generation after switch = %d", g)
	}
	info.set("", "", errors.New("connection refused"))
	if err := w.Poll(ctx); err == nil || h.v.Load() != -1 {
		t.Fatalf("poll error = %v, health %d", err, h.v.Load())
	}
}

func TestWatcherWakesOnSwitchMaster(t *testing.T) {
	mr := miniredis.RunT(t)
	info := &fakeInfo{}
	info.set("master", "r1", nil)
	sentinel := redis.NewSentinelClient(&redis.Options{Addr: mr.Addr()})
	defer sentinel.Close()
	tr := NewTracker(newMemStore(), TrackerOptions{})
	w := &Watcher{Master: info, Sentinel: sentinel, Tracker: tr, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor(t, func() bool { _, g := tr.Current(); return g == 1 })
	info.set("master", "r2", nil)
	// The subscription is set up asynchronously; publish until it lands.
	waitFor(t, func() bool {
		mr.Publish(switchMasterChannel, "mymaster 10.0.0.1 6379 10.0.0.2 6379")
		_, g := tr.Current()
		return g == 2
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestParseReplication(t *testing.T) {
	role, replid := ParseReplication("# Replication\r\nrole:master\r\nmaster_replid:abc\r\nmaster_replid2:000\r\nnoise\r\n")
	if role != "master" || replid != "abc" {
		t.Fatalf("%q %q", role, replid)
	}
}
