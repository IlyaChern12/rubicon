package redisproxy

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/resp"
)

// fakeSentinel answers SENTINEL get-master-addr-by-name with a settable
// address and refuses everything else.
type fakeSentinel struct {
	ln     net.Listener
	master atomic.Value
}

func newFakeSentinel(t *testing.T, master string) *fakeSentinel {
	t.Helper()
	ln, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSentinel{ln: ln}
	f.master.Store(master)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeSentinel) handle(c net.Conn) {
	defer c.Close()
	r := resp.NewReader(c, resp.Limits{})
	w := resp.NewWriter(c)
	var cmd resp.Command
	for {
		if err := r.ReadCommand(&cmd); err != nil {
			return
		}
		if cmd.Is("SENTINEL") && len(cmd.Args) == 3 && resp.EqualFold(cmd.Args[1], "GET-MASTER-ADDR-BY-NAME") {
			if string(cmd.Args[2]) != "mymaster" {
				_ = w.WriteValue(resp.Value{Kind: resp.KindArray, Nil: true})
			} else {
				addr, _ := f.master.Load().(string)
				host, port, _ := strings.Cut(addr, ":")
				_ = w.WriteValue(resp.ArrayOf(resp.BulkString([]byte(host)), resp.BulkString([]byte(port))))
			}
		} else {
			_ = w.WriteValue(resp.ErrorValue("ERR unknown command"))
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func TestSentinelDialer(t *testing.T) {
	f := newFakeMaster(t)
	host, port, _ := strings.Cut(f.Addr(), ":")
	// Sentinel announces an address that is only reachable after mapping.
	s := newFakeSentinel(t, "10.0.0.5:"+port)
	dead, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := dead.Addr().String()
	_ = dead.Close()

	d := &SentinelDialer{
		Sentinels:  []string{deadAddr, s.ln.Addr().String()},
		MasterName: "mymaster",
		Timeout:    time.Second,
		AddrMap:    func(a string) string { return strings.Replace(a, "10.0.0.5", host, 1) },
	}
	defer d.Close()
	ctx := context.Background()
	conn, err := d.DialMaster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	tp := startProxy(t, "", Config{}, func(deps *Deps) { deps.Dialer = d })
	c := tp.client(t, 3)
	if ok, err := c.SetNX(ctx, "k", "tok", time.Second).Result(); err != nil || !ok {
		t.Fatalf("acquire through sentinel = %v, %v", ok, err)
	}

	bad := &SentinelDialer{Sentinels: []string{s.ln.Addr().String()}, MasterName: "other", Timeout: time.Second}
	defer bad.Close()
	if _, err := bad.DialMaster(ctx); err == nil {
		t.Fatal("unknown master dialed")
	}
	none := &SentinelDialer{MasterName: "mymaster"}
	if _, err := none.DialMaster(ctx); err == nil {
		t.Fatal("dial without sentinels")
	}
	unreachable := &SentinelDialer{Sentinels: []string{s.ln.Addr().String()}, MasterName: "mymaster", Timeout: time.Second}
	defer unreachable.Close()
	s.master.Store(deadAddr)
	if _, err := unreachable.DialMaster(ctx); err == nil {
		t.Fatal("dead master dialed")
	}
}
