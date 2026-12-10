package redisproxy

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/lockproto"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

// startStubRedis serves just enough of Redis for the proxy handshake, SET
// and GET, with constant replies, so that the benchmark measures the
// proxy and not the server.
func startStubRedis(b *testing.B) string {
	b.Helper()
	ln, err := listen()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveStub(c)
		}
	}()
	return ln.Addr().String()
}

func serveStub(c net.Conn) {
	defer c.Close()
	r := resp.NewReader(c, resp.Limits{})
	w := resp.NewWriter(c)
	var cmd resp.Command
	for {
		if err := r.ReadCommand(&cmd); err != nil {
			return
		}
		switch {
		case cmd.Is("HELLO"):
			_ = w.WriteRaw([]byte("-ERR unknown command 'HELLO'\r\n"))
		case cmd.Is("GET"):
			_ = w.WriteRaw([]byte("$5\r\nvalue\r\n"))
		case cmd.Is("INFO"):
			_ = w.WriteValue(resp.BulkString([]byte("role:master\r\nmaster_replid:stub\r\n")))
		case cmd.Is("SCRIPT") && len(cmd.Args) == 3:
			_ = w.WriteValue(resp.BulkString([]byte(lockproto.SHA1Hex(cmd.Args[2]))))
		case cmd.Is("EVALSHA"):
			_ = w.WriteRaw([]byte("*3\r\n:1\r\n:1\r\n:1\r\n"))
		default:
			_ = w.WriteRaw([]byte("+OK\r\n"))
		}
		if r.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return
			}
		}
	}
}

// BenchmarkGetSet measures SET and GET round trips directly against the
// stub and through the proxy on loopback; the difference per operation is
// the latency the proxy adds. The acquire case is a SET NX PX rewritten
// into the epoch script.
func BenchmarkGetSet(b *testing.B) {
	addr := startStubRedis(b)
	newClient := func(b *testing.B, addr string) *redis.Client {
		c := redis.NewClient(&redis.Options{Addr: addr, PoolSize: 1, DisableIdentity: true, Protocol: 2})
		b.Cleanup(func() { _ = c.Close() })
		return c
	}
	getSet := func(b *testing.B, c *redis.Client) {
		ctx := context.Background()
		b.ReportAllocs()
		for b.Loop() {
			if err := c.Set(ctx, "bench", "value", 0).Err(); err != nil {
				b.Fatal(err)
			}
			if err := c.Get(ctx, "bench").Err(); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("direct", func(b *testing.B) { getSet(b, newClient(b, addr)) })
	b.Run("proxy", func(b *testing.B) {
		tp := startProxy(b, addr, Config{}, nil)
		getSet(b, newClient(b, tp.addr))
	})
	b.Run("acquire", func(b *testing.B) {
		tp := startProxy(b, addr, Config{}, nil)
		c := newClient(b, tp.addr)
		ctx := context.Background()
		b.ReportAllocs()
		for b.Loop() {
			if err := c.SetNX(ctx, "bench-lock", "t", time.Second).Err(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
