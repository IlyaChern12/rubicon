//go:build integration

package telemetry

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
	"github.com/IlyaChern12/rubicon/internal/redisproxy"
)

const (
	rolePassword = "secret"
	// envRedisImage overrides the Redis image, e.g. with a registry mirror.
	envRedisImage = "RUBICON_TEST_REDIS_IMAGE"
)

var srv *fencetest.Server

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	srv, err = fencetest.Start(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, role := range []string{contracts.RoleGateway, contracts.RoleControl} {
		if err := srv.SetLogin(ctx, role, rolePassword); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	_ = srv.Terminate(ctx)
	os.Exit(code)
}

func startRedis(ctx context.Context, t *testing.T) string {
	t.Helper()
	image := "redis:7.4-alpine"
	if v := os.Getenv(envRedisImage); v != "" {
		image = v
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{"6379/tcp"},
			Cmd:          []string{"redis-server", "--save", "", "--appendonly", "no", "--maxmemory-policy", "noeviction"},
			WaitingFor:   wait.ForLog("Ready to accept connections").WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "6379/tcp")
	if err != nil {
		t.Fatal(err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port.Port())
}

// oneGeneration stands in for generation.Tracker: every master gets
// generation 1, which is all the hold path needs.
type oneGeneration struct {
	mu     sync.Mutex
	replid string
}

func (g *oneGeneration) Generation(_ context.Context, replid string) (int64, error) {
	g.mu.Lock()
	g.replid = replid
	g.mu.Unlock()
	return 1, nil
}

func (g *oneGeneration) Current() (string, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.replid == "" {
		return "", 0
	}
	return g.replid, 1
}

// TestFR10_HoldHistogramsReachPostgres runs redsync locks through the Redis
// proxy with the aggregator as its HoldObserver: released and expired holds
// end up in fence.hold_histogram and in rubicon_lock_hold_seconds.
func TestFR10_HoldHistogramsReachPostgres(t *testing.T) {
	ctx := t.Context()
	db := srv.NewDatabase(t)
	gw := db.Connect(t, contracts.RoleGateway, rolePassword)
	ctl := db.Connect(t, contracts.RoleControl, rolePassword)

	reg := prometheus.NewRegistry()
	metrics, err := contracts.NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	agg, err := NewHoldAggregator(AggregatorConfig{GatewayID: "gateway-1", Interval: time.Hour},
		AggregatorDeps{Store: gw, Metric: metrics.LockHold})
	if err != nil {
		t.Fatal(err)
	}
	if err := agg.Patterns().SetMappings([]contracts.Mapping{{Name: "accounts", LockKeyPattern: "lock:account:{id}"}}); err != nil {
		t.Fatal(err)
	}

	cache := redisproxy.NewMemoryCache(nil, redisproxy.HoldOnExpire(agg))
	proxy, err := redisproxy.New(redisproxy.Config{GatewayID: "gateway-1"}, redisproxy.Deps{
		Dialer:      redisproxy.NetDialer{Addr: startRedis(ctx, t), Timeout: 5 * time.Second},
		Generations: &oneGeneration{},
		Identify:    redisproxy.StaticClient("pod-a"),
		Cache:       cache,
		Metrics:     metrics,
		Hold:        agg,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- proxy.Serve(serveCtx, ln) }()
	t.Cleanup(func() {
		stop()
		<-served
	})

	rdb := redis.NewClient(&redis.Options{Addr: ln.Addr().String(), DisableIdentity: true})
	t.Cleanup(func() { _ = rdb.Close() })
	rs := redsync.New(goredis.NewPool(rdb))

	const released = 20
	for i := range released {
		m := rs.NewMutex(fmt.Sprintf("lock:account:%d", i), redsync.WithExpiry(10*time.Second), redsync.WithTries(1))
		if err := m.LockContext(ctx); err != nil {
			t.Fatalf("lock %d: %v", i, err)
		}
		time.Sleep(time.Duration(i%5+1) * time.Millisecond)
		if ok, err := m.UnlockContext(ctx); !ok || err != nil {
			t.Fatalf("unlock %d: %v %v", i, ok, err)
		}
	}
	// A lock that is never released counts with its whole lease once the
	// cache notices the expiry.
	m := rs.NewMutex("lock:sku:7", redsync.WithExpiry(300*time.Millisecond), redsync.WithTries(1))
	if err := m.LockContext(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	cache.Sweep()

	if err := agg.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	rows, err := ctl.Query(ctx, `SELECT pattern, gateway_id, window_ms, sample_count, max_hold_ms, histogram
		FROM fence.hold_histogram ORDER BY pattern`)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		pattern, gateway string
		window           int32
		count, maxMS     int64
		data             []byte
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.pattern, &r.gateway, &r.window, &r.count, &r.maxMS, &r.data); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d rows", len(got))
	}
	sku, acc := got[0], got[1]
	if acc.pattern != "lock:account:{id}" || acc.gateway != "gateway-1" || acc.count != released || acc.maxMS > 1000 {
		t.Fatalf("account row %s %s %d %d", acc.pattern, acc.gateway, acc.count, acc.maxMS)
	}
	if sku.pattern != "lock:*" || sku.count != 1 || sku.maxMS < 250 || sku.maxMS > 400 {
		t.Fatalf("expired lock row %s %d %d", sku.pattern, sku.count, sku.maxMS)
	}
	h, err := DecodeHistogram(acc.data)
	if err != nil || h.Count() != released || h.Layout() != DefaultLayout() {
		t.Fatalf("stored histogram %v %v", h, err)
	}

	// The same window sent again (a retry after a lost reply) is ignored.
	if _, err := gw.Exec(ctx, InsertHoldHistograms, "gateway-1", []string{acc.pattern},
		[]time.Time{mustStart(t, ctl, acc.pattern)}, []int32{1}, []int64{99}, []int64{1}, [][]byte{acc.data}); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := ctl.QueryRow(ctx, "SELECT sum(sample_count) FROM fence.hold_histogram").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != released+1 {
		t.Fatalf("retry changed the stored windows: %d samples", total)
	}

	web := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	t.Cleanup(web.Close)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, web.URL+"/metrics", http.NoBody)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, want := range []string{
		fmt.Sprintf(`rubicon_lock_hold_seconds_count{pattern="lock:account:{id}"} %d`, released),
		`rubicon_lock_hold_seconds_count{pattern="lock:*"} 1`,
		`rubicon_lock_ops_total{lib="redsync",op="acquire",result="ok"}`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
}

func mustStart(t *testing.T, q *pgxpool.Pool, pattern string) time.Time {
	t.Helper()
	var ts time.Time
	if err := q.QueryRow(t.Context(), "SELECT bucket_start FROM fence.hold_histogram WHERE pattern = $1", pattern).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	return ts
}
