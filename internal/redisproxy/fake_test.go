package redisproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/journal"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

func listen() (net.Listener, error) {
	return listenContext(context.Background())
}

func listenContext(ctx context.Context) (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp", "127.0.0.1:0")
}

func dial(addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(context.Background(), "tcp", addr)
}

// fakeMaster puts a thin RESP front in front of miniredis: it answers
// INFO replication itself, since miniredis has no replication section, and
// can pretend to be a demoted master.
type fakeMaster struct {
	mr       *miniredis.Miniredis
	ln       net.Listener
	role     atomic.Value
	replid   atomic.Value
	readonly atomic.Bool
	infos    atomic.Int64
	wg       sync.WaitGroup
}

func newFakeMaster(t testing.TB) *fakeMaster {
	t.Helper()
	mr := miniredis.RunT(t)
	ln, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeMaster{mr: mr, ln: ln}
	f.role.Store("master")
	f.replid.Store("replid-a")
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeMaster) Addr() string { return f.ln.Addr().String() }

func (f *fakeMaster) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer c.Close()
			f.handle(c)
		}()
	}
}

func (f *fakeMaster) handle(c net.Conn) {
	up, err := dial(f.mr.Addr())
	if err != nil {
		return
	}
	defer up.Close()
	r := resp.NewReader(c, resp.Limits{})
	w := resp.NewWriter(c)
	ur := resp.NewReader(up, resp.Limits{})
	var cmd resp.Command
	var buf []byte
	for {
		if err := r.ReadCommand(&cmd); err != nil {
			return
		}
		switch {
		case cmd.Is("INFO") && len(cmd.Args) == 2 && resp.EqualFold(cmd.Args[1], "REPLICATION"):
			f.infos.Add(1)
			info := fmt.Sprintf("# Replication\r\nrole:%s\r\nconnected_slaves:0\r\nmaster_replid:%s\r\nmaster_repl_offset:0\r\n",
				f.role.Load(), f.replid.Load())
			_ = w.WriteValue(resp.BulkString([]byte(info)))
		case cmd.Is("SUBSCRIBE") || cmd.Is("PSUBSCRIBE"):
			if _, err := up.Write(cmd.Raw); err != nil {
				return
			}
			_ = w.Flush()
			go func() {
				_, _ = io.Copy(up, c)
				_ = up.Close()
			}()
			_, _ = io.Copy(c, up)
			return
		case f.readonly.Load() && (cmd.Is("SET") || cmd.Is("EVAL") || cmd.Is("EVALSHA")):
			_ = w.WriteValue(resp.ErrorValue("READONLY You can't write against a read only replica."))
		default:
			if _, err := up.Write(cmd.Raw); err != nil {
				return
			}
			buf, _, err = ur.ReadRaw(buf[:0])
			if err != nil {
				return
			}
			_ = w.WriteRaw(buf)
		}
		if r.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return
			}
		}
	}
}

// fakeGens is a GenerationSource with a fixed table and an error switch.
type fakeGens struct {
	mu      sync.Mutex
	next    int64
	byID    map[string]int64
	current string
	fail    error
	calls   int
}

func newFakeGens() *fakeGens { return &fakeGens{next: 1, byID: map[string]int64{}} }

func (g *fakeGens) Generation(_ context.Context, replid string) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if g.fail != nil {
		return 0, g.fail
	}
	gen, ok := g.byID[replid]
	if !ok {
		gen = g.next
		g.next++
		g.byID[replid] = gen
	}
	if gen >= g.byID[g.current] {
		g.current = replid
	}
	return gen, nil
}

func (g *fakeGens) Current() (string, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.current, g.byID[g.current]
}

func (g *fakeGens) setFail(err error) {
	g.mu.Lock()
	g.fail = err
	g.mu.Unlock()
}

// sink records journal events.
type sink struct {
	mu     sync.Mutex
	events []contracts.Event
}

func (s *sink) Emit(_ context.Context, ev contracts.Event) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	return nil
}

func (s *sink) ofType(t contracts.EventType) []contracts.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []contracts.Event
	for i := range s.events {
		if s.events[i].Type == t {
			out = append(out, s.events[i])
		}
	}
	return out
}

var _ journal.Sink = (*sink)(nil)

type fixedTTL map[contracts.LockKey]time.Duration

func (f fixedTTL) Recommend(k contracts.LockKey) (time.Duration, bool) {
	d, ok := f[k]
	return d, ok
}

type health struct{ ok atomic.Int32 }

func (h *health) SetRedisAvailable(ok bool) {
	if ok {
		h.ok.Store(1)
	} else {
		h.ok.Store(-1)
	}
}

type holds struct {
	mu sync.Mutex
	n  int
}

func (h *holds) ObserveHold(contracts.LockKey, time.Duration) {
	h.mu.Lock()
	h.n++
	h.mu.Unlock()
}

type testProxy struct {
	srv    *Server
	addr   string
	gens   *fakeGens
	sink   *sink
	cache  *MemoryCache
	health *health
	holds  *holds
}

func startProxy(t testing.TB, upstream string, cfg Config, mutate func(*Deps)) *testProxy {
	t.Helper()
	tp := &testProxy{gens: newFakeGens(), sink: &sink{}, cache: NewMemoryCache(nil, nil), health: &health{}, holds: &holds{}}
	deps := Deps{
		Dialer:      NetDialer{Addr: upstream, Timeout: time.Second},
		Generations: tp.gens,
		Identify:    StaticClient("billing-0"),
		Cache:       tp.cache,
		Journal:     tp.sink,
		Health:      tp.health,
		Hold:        tp.holds,
	}
	if mutate != nil {
		mutate(&deps)
	}
	if cfg.UpstreamTimeout == 0 {
		cfg.UpstreamTimeout = 2 * time.Second
	}
	srv, err := New(cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ln, err := listenContext(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("Serve: %v", err)
		}
	})
	tp.srv, tp.addr = srv, ln.Addr().String()
	return tp
}

func (tp *testProxy) client(t *testing.T, proto int) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: tp.addr, Protocol: proto, MaxRetries: -1, DisableIdentity: true})
	t.Cleanup(func() { _ = c.Close() })
	return c
}
