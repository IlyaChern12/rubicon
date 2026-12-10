package gateway

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/IlyaChern12/rubicon/internal/config"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	c := config.Default()
	c.GatewayID = "gw-test"
	c.Upstream.Redis.Addrs = []string{"127.0.0.1:1"}
	c.Upstream.Postgres.Addr = "127.0.0.1:1"
	c.Upstream.Postgres.Database = "demo"
	c.Upstream.Postgres.DialTimeout = 100 * time.Millisecond
	c.ClientIdentity.ClientID = "pod-a"
	c.Listeners.Redis.Addr = "127.0.0.1:0"
	c.Listeners.Postgres.Addr = "127.0.0.1:0"
	return c
}

func testSettings(t *testing.T) Settings {
	t.Helper()
	e := baseEnv()
	e[EnvPolicyRefresh] = "100ms"
	s, err := LoadSettings(e.environ(), e.lookup)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewVariants(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*config.Config)
		want   string
	}{
		{"sidecar with sentinel", func(*config.Config) {}, ""},
		{"direct", func(c *config.Config) { c.Upstream.Redis.Mode = config.RedisModeDirect }, ""},
		{"pool", func(c *config.Config) {
			c.ClientIdentity.Mode = config.IdentityProxyProtocol
			c.ClientIdentity.TrustedProxies = []string{"10.0.0.0/8"}
		}, ""},
		{"tls require", func(c *config.Config) { c.Upstream.Postgres.TLSMode = "require" }, ""},
		{"tls verify-full", func(c *config.Config) { c.Upstream.Postgres.TLSMode = "verify-full" }, ""},
		{"bad tls", func(c *config.Config) { c.Upstream.Postgres.TLSMode = "prefer" }, "tls_mode"},
		{"bad pg addr", func(c *config.Config) { c.Upstream.Postgres.Addr = "nohost" }, "upstream.postgres.addr"},
		{"bad identity", func(c *config.Config) { c.ClientIdentity.ClientID = "" }, "RUBICON_CLIENT_ID"},
		{"bad default mode", func(c *config.Config) { c.Defaults.Mode = "enforce" }, "default mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testConfig(t)
			tt.mutate(&c)
			g, err := New(context.Background(), c, testSettings(t), Options{})
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %v, want containing %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			g.close()
		})
	}
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestHandler(t *testing.T) {
	g, err := New(context.Background(), testConfig(t), testSettings(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	h := g.Handler()

	steps := []struct {
		name     string
		apply    func()
		live     int
		ready    string
		readyRes int
	}{
		{"start", func() {}, 503, "redis unavailable", 503},
		{"redis up", func() { g.health.SetRedisAvailable(true) }, 503, "no generation", 503},
		{"generation", func() {
			if _, err := g.tracker.Generation(context.Background(), "replid"); err == nil {
				t.Fatal("tracker has no store here")
			}
		}, 503, "no generation", 503},
	}
	for _, s := range steps {
		s.apply()
		if code, _ := get(t, h, "/healthz"); code != s.live {
			t.Errorf("%s: /healthz = %d", s.name, code)
		}
		if code, body := get(t, h, "/readyz"); code != s.readyRes || body != s.ready {
			t.Errorf("%s: /readyz = %d %q", s.name, code, body)
		}
	}
	if code, body := get(t, h, "/metrics"); code != 200 || !strings.Contains(body, "rubicon_fail_closed 1") {
		t.Errorf("/metrics = %d", code)
	}
	g.listening.Store(2)
	if code, _ := get(t, h, "/healthz"); code != 200 || !g.Live() {
		t.Errorf("listeners serving: /healthz = %d", code)
	}
	g.draining.Store(true)
	if code, body := get(t, h, "/readyz"); code != 503 || body != "draining" {
		t.Errorf("draining: /readyz = %d %q", code, body)
	}
}

// TestRunWaitsForStorages: without PostgreSQL the gateway never opens its
// listeners, keeps the ops endpoint up and stops cleanly on cancel.
func TestRunWaitsForStorages(t *testing.T) {
	mr := miniredis.RunT(t)
	c := testConfig(t)
	c.Upstream.Redis.Mode = config.RedisModeDirect
	c.Upstream.Redis.Addrs = []string{mr.Addr()}
	var logs bytes.Buffer
	g, err := New(context.Background(), c, testSettings(t), Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var lc net.ListenConfig
	ops, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx, ops) }()

	url := "http://" + ops.Addr().String()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url+"/readyz", http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			// miniredis has no replication info, so the gateway may stop
			// at any of the checks; it must answer and say why.
			if resp.StatusCode == http.StatusServiceUnavailable && len(body) > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("ops endpoint not answering: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ra, pa := g.Addrs(); ra != nil || pa != nil || g.Ready() {
		t.Fatal("listeners must stay closed while PostgreSQL is unreachable")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestLockServiceTimeout(t *testing.T) {
	c := config.Default()
	for _, tt := range []struct{ dial, want time.Duration }{
		{10 * time.Millisecond, 100 * time.Millisecond},
		{500 * time.Millisecond, 500 * time.Millisecond},
		{5 * time.Second, time.Second},
	} {
		c.Upstream.Redis.DialTimeout = tt.dial
		if got := lockServiceTimeout(c); got != tt.want {
			t.Errorf("dial %s: %s, want %s", tt.dial, got, tt.want)
		}
	}
}

func TestNewPersist(t *testing.T) {
	g, err := New(context.Background(), testConfig(t), testSettings(t), Options{Persist: true})
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	if g.outbox == nil || g.holds == nil {
		t.Fatal("journal and hold times must reach PostgreSQL")
	}
	own, err := New(context.Background(), testConfig(t), testSettings(t), Options{Persist: true, Hold: NoHold{}})
	if err != nil {
		t.Fatal(err)
	}
	defer own.close()
	if own.holds != nil {
		t.Fatal("an explicit observer replaces the aggregator")
	}
}
