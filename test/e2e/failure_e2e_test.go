//go:build e2e

package e2e

import (
	"context"
	"encoding/csv"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	compose "github.com/IlyaChern12/rubicon/test/e2e/stand"
)

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// TestE2E_Bypass checks FR-13: the credentials a service has open only the
// gateway; with database credentials handed out by mistake a write without
// the gateway is refused by the trigger.
func TestE2E_Bypass(t *testing.T) {
	protect(t, contracts.ModeProtect)
	ctx := t.Context()
	gwPass := envOr("APP_INVENTORY_GATEWAY_PASSWORD", "inventory-gw-dev")
	dbPass := envOr("APP_INVENTORY_PASSWORD", "inventory-dev")

	for _, host := range []string{"pgbouncer:6432", "postgres-primary:5432"} {
		out, err := gw.PsqlAs(ctx, fmt.Sprintf("postgres://app_inventory:%s@%s/demo?sslmode=disable", gwPass, host), "SELECT 1")
		// PostgreSQL says "password authentication failed", PgBouncer says
		// "SASL authentication failed".
		if err == nil || !strings.Contains(err.Error(), "authentication failed") {
			t.Fatalf("service credentials against %s: %q %v", host, out, err)
		}
	}
	redisPass := envOr("REDIS_APP_GATEWAY_PASSWORD", "app-gw-dev")
	out, err := gw.Compose(ctx, "exec", "-T", "redis-master", "redis-cli", "--no-auth-warning",
		"--user", "app", "--pass", redisPass, "set", "lock:sku:sku-1", "x", "NX", "PX", "1000")
	// redis-cli goes on after a failed AUTH, so the command itself meets
	// NOAUTH, or WRONGPASS on newer versions.
	if res := out + fmt.Sprint(err); !strings.Contains(res, "NOAUTH") && !strings.Contains(res, "WRONGPASS") {
		t.Fatalf("service credentials against Redis: %q %v", out, err)
	}

	for _, host := range []string{"pgbouncer:6432", "postgres-primary:5432"} {
		_, err := gw.PsqlAs(ctx, fmt.Sprintf("postgres://app_inventory:%s@%s/demo?sslmode=disable", dbPass, host),
			"UPDATE inventory SET qty = qty WHERE sku = 'sku-1'")
		if err == nil || !strings.Contains(err.Error(), contracts.ReasonMissingVia) {
			t.Fatalf("write without the gateway through %s: %v", host, err)
		}
	}
}

// TestE2E_NoCodeChange checks NFR-01: the services behind the gateway run
// the very images of the baseline, only their environment differs, and only
// in addresses and credentials.
func TestE2E_NoCodeChange(t *testing.T) {
	ctx := t.Context()
	cfg, err := gw.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"REDIS_ADDR": true, "REDIS_PASSWORD": true, "DATABASE_URL": true, "INSTANCE_ID": true}
	for base, routed := range map[string][]string{
		"inventory-a": {"inventory-gw-a", "inventory-gw-b", "inventory-pool-a", "inventory-pool-b"},
		"billing-a":   {"billing-gw-a", "billing-gw-b"},
	} {
		b := cfg[base]
		for _, name := range routed {
			r := cfg[name]
			if r.Image != b.Image || !slices.Equal(r.Entrypoint, b.Entrypoint) || !slices.Equal(r.Command, b.Command) {
				t.Errorf("%s differs from %s beyond the environment: %s vs %s", name, base, r.Image, b.Image)
			}
			if (r.Build == nil) != (b.Build == nil) || r.Build != nil && *r.Build != *b.Build {
				t.Errorf("%s is built differently from %s", name, base)
			}
			keys := map[string]bool{}
			for k := range maps.Keys(b.Environment) {
				keys[k] = true
			}
			for k := range maps.Keys(r.Environment) {
				keys[k] = true
			}
			for k := range keys {
				if b.Environment[k] != r.Environment[k] && !allowed[k] {
					t.Errorf("%s: %s=%q, baseline %q", name, k, r.Environment[k], b.Environment[k])
				}
			}
			running, err := gw.ContainerImage(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			tagged, err := gw.ImageID(ctx, b.Image)
			if err != nil {
				t.Fatal(err)
			}
			if running != tagged {
				t.Errorf("%s runs %s, the baseline image %s is %s", name, running, b.Image, tagged)
			}
		}
	}
}

// TestE2E_RedisDown checks NFR-06: Toxiproxy cuts the gateways off Redis
// while A holds a lock; in protect mode A's write is refused, in observe
// mode it passes and the gateway logs fail_closed.
func TestE2E_RedisDown(t *testing.T) {
	a := url(t, "pod-inventory-a")
	for _, mode := range []contracts.Mode{contracts.ModeProtect, contracts.ModeObserve} {
		t.Run(string(mode), func(t *testing.T) {
			protect(t, mode)
			reset(t)
			ctx := t.Context()
			since := time.Now()
			done := make(chan compose.Call, 1)
			go func() { done <- compose.Request(ctx, a, compose.KindInventory, "sku-1", 8*time.Second) }()
			time.Sleep(2 * time.Second)
			if err := gw.SetToxiproxy(ctx, "redis", false); err != nil {
				t.Fatal(err)
			}
			restored := false
			restore := func() {
				if !restored {
					restored = true
					if err := gw.SetToxiproxy(context.Background(), "redis", true); err != nil {
						t.Errorf("restore redis: %v", err)
					}
				}
			}
			defer restore()
			call := <-done
			restore()
			t.Logf("A: %d %s", call.Status, call.Message())
			if mode == contracts.ModeProtect {
				if call.Status != http.StatusConflict || !strings.Contains(call.Message(), contracts.ReasonLockServiceUnavailable) {
					t.Fatalf("protect mode must refuse the write: %d %s", call.Status, call.Message())
				}
			} else if call.Status != http.StatusOK {
				t.Fatalf("observe mode must let the write through: %d %s", call.Status, call.Message())
			}
			logs, err := gw.Logs(ctx, "rubicon-inventory-a", since)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs, `"event_type":"fail_closed"`) {
				t.Errorf("no fail_closed event in the gateway log")
			}
			if took, last := compose.WaitReady(ctx, a, compose.KindInventory, "sku-1", 60*time.Second); last.Status != http.StatusOK {
				t.Fatalf("no recovery after Redis came back within %s: %d %s", took, last.Status, last.Message())
			}
			verifyClean(t)
		})
	}
}

// load keeps two services reserving sku-2 until stop is closed and counts
// the outcomes.
type load struct {
	ok, failed atomic.Int64
	wg         sync.WaitGroup
	stop       chan struct{}
}

func startLoad(ctx context.Context, urls ...string) *load {
	l := &load{stop: make(chan struct{})}
	for _, u := range urls {
		l.wg.Go(func() {
			for {
				select {
				case <-l.stop:
					return
				default:
				}
				cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				c := compose.Request(cctx, u, compose.KindInventory, "sku-2", 0)
				cancel()
				if c.Status == http.StatusOK {
					l.ok.Add(1)
				} else {
					l.failed.Add(1)
					time.Sleep(100 * time.Millisecond)
				}
			}
		})
	}
	return l
}

func (l *load) finish() (ok, failed int64) {
	close(l.stop)
	l.wg.Wait()
	return l.ok.Load(), l.failed.Load()
}

// TestE2E_SentinelFailover checks FR-11 and NFR-10: SENTINEL FAILOVER under
// load of two services; epochs after the switch belong to a newer
// generation and the data stay consistent.
func TestE2E_SentinelFailover(t *testing.T) {
	protect(t, contracts.ModeProtect)
	reset(t)
	ctx := t.Context()
	l := startLoad(ctx, url(t, "pod-inventory-a"), url(t, "pod-inventory-b"))
	time.Sleep(5 * time.Second)
	genBefore, err := gw.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	epochBefore, _, err := gw.FenceEpoch(ctx, "lock:sku:sku-2")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	before, after, err := gw.Failover(ctx, 60*time.Second)
	if err != nil {
		l.finish()
		t.Fatal(err)
	}
	t.Logf("master %s -> %s", before, after)
	t.Cleanup(func() {
		// Switch back, so later tests reach the master through Toxiproxy.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, _, err := gw.Failover(ctx, 60*time.Second); err != nil {
			t.Errorf("fail back: %v", err)
		}
		time.Sleep(5 * time.Second)
	})
	// NFR-10: both services work again within 30 s of the command.
	for _, pod := range []string{"pod-inventory-a", "pod-inventory-b"} {
		_, last := compose.WaitReady(ctx, url(t, pod), compose.KindInventory, "sku-1", max(time.Second, 30*time.Second-time.Since(started)))
		if last.Status != http.StatusOK {
			l.finish()
			t.Fatalf("%s did not recover within 30 s: %d %s", pod, last.Status, last.Message())
		}
	}
	t.Logf("services recovered %s after the failover command", time.Since(started).Round(100*time.Millisecond))

	// Redis replicates asynchronously: the old master may confirm a release
	// the new one never sees. The gateway repeats it there, so the key under
	// load does not wait for its lease to end.
	took := waitNewEpoch(ctx, "lock:sku:sku-2", genBefore, started)
	t.Logf("the key under load works again %s after the failover command", took.Round(100*time.Millisecond))
	if took > 30*time.Second {
		t.Errorf("the key under load was stuck for %s", took)
	}
	time.Sleep(10 * time.Second)
	ok, failed := l.finish()
	t.Logf("reservations: %d ok, %d failed", ok, failed)

	genAfter, err := gw.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	epochAfter, _, err := gw.FenceEpoch(ctx, "lock:sku:sku-2")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("generation %d -> %d, epoch of lock:sku:sku-2 %s -> %s", genBefore, genAfter, epochBefore, epochAfter)
	if genAfter <= genBefore {
		t.Fatalf("generation did not grow: %d -> %d", genBefore, genAfter)
	}
	if epochAfter.Generation != genAfter || epochAfter.Compare(epochBefore) <= 0 {
		t.Fatalf("epoch after the failover %s must be newer than %s and in generation %d", epochAfter, epochBefore, genAfter)
	}
	if took, last := compose.WaitReady(ctx, url(t, "pod-inventory-a"), compose.KindInventory, "sku-2", 30*time.Second); last.Status != http.StatusOK {
		t.Fatalf("service did not recover within %s: %d %s", took, last.Status, last.Message())
	}
	verifyClean(t)
}

// postgresSessions returns the number of PostgreSQL sessions HAProxy has
// open to each pool replica.
func postgresSessions(t *testing.T) map[string]int {
	t.Helper()
	out, err := gw.Compose(t.Context(), "exec", "-T", "haproxy", "wget", "-qO-", "http://127.0.0.1:8404/stats;csv")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(out, "# "))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	col := slices.Index(recs[0], "scur")
	sessions := map[string]int{}
	for _, r := range recs[1:] {
		if r[0] == "gateways_postgres" && strings.HasPrefix(r[1], "gateway-") {
			sessions[r[1]], _ = strconv.Atoi(r[col])
		}
	}
	return sessions
}

// TestE2E_GatewayKilled checks NFR-10: a pool replica is killed in the
// middle of a transaction. The transaction is rolled back, the service
// reconnects through HAProxy to the other replica within 10 s and the data
// stay consistent.
func TestE2E_GatewayKilled(t *testing.T) {
	protect(t, contracts.ModeProtect)
	reset(t)
	ctx := t.Context()
	poolA := url(t, "inventory-pool-a")
	if _, last := compose.WaitReady(ctx, poolA, compose.KindInventory, "sku-2", time.Minute); last.Status != http.StatusOK {
		t.Fatalf("pool service not ready: %d %s", last.Status, last.Message())
	}
	if _, err := gw.SQL(ctx, `INSERT INTO inventory (sku, qty) VALUES ('sku-kill', 5)
		ON CONFLICT (sku) DO UPDATE SET qty = 5`); err != nil {
		t.Fatal(err)
	}
	gwPass := envOr("APP_INVENTORY_GATEWAY_PASSWORD", "inventory-gw-dev")
	// The pool services keep idle connections; the replica that gets one
	// more session is the one serving the transaction.
	baseline := postgresSessions(t)
	txDone := make(chan error, 1)
	go func() {
		_, err := gw.PsqlAs(ctx, fmt.Sprintf("postgres://app_inventory:%s@haproxy:5432/demo?sslmode=disable", gwPass),
			"BEGIN; UPDATE inventory SET qty = 0 WHERE sku = 'sku-kill'; SELECT pg_sleep(20); COMMIT;")
		txDone <- err
	}()
	var victim string
	deadline := time.Now().Add(10 * time.Second)
	for victim == "" && time.Now().Before(deadline) {
		for name, n := range postgresSessions(t) {
			if n > baseline[name] {
				victim = name
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if victim == "" {
		t.Fatal("no pool replica has the transaction")
	}
	time.Sleep(time.Second)
	killedAt := time.Now()
	if err := gw.Kill(ctx, victim); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := gw.Start(ctx, victim); err != nil {
			t.Errorf("start %s again: %v", victim, err)
		}
	})
	if err := <-txDone; err == nil {
		t.Fatal("the transaction through the killed replica must fail")
	}
	// HAProxy spreads the two pool services by source address, so at least
	// one of them had its connections on the killed replica.
	for _, svc := range []string{"inventory-pool-a", "inventory-pool-b"} {
		took, last := compose.WaitReady(ctx, url(t, svc), compose.KindInventory, "sku-2", 30*time.Second)
		since := time.Since(killedAt)
		t.Logf("killed %s; %s answered after %s (%s since the kill)", victim, svc, took, since)
		if last.Status != http.StatusOK {
			t.Fatalf("%s did not recover: %d %s", svc, last.Status, last.Message())
		}
		if since > 10*time.Second {
			t.Errorf("%s recovered %s after the kill, NFR-10 allows 10 s", svc, since)
		}
	}
	qty, err := gw.SQL(ctx, "SELECT qty FROM inventory WHERE sku = 'sku-kill'")
	if err != nil {
		t.Fatal(err)
	}
	if qty != "5" {
		t.Fatalf("the interrupted transaction left qty = %s", qty)
	}
	verifyClean(t)
}

// TestE2E_AllGatewaysDown: with the sidecar and both pool replicas gone, a
// stalled owner cannot write at all; nothing late gets through.
func TestE2E_AllGatewaysDown(t *testing.T) {
	protect(t, contracts.ModeProtect)
	reset(t)
	ctx := t.Context()
	a := url(t, "pod-inventory-a")
	if _, last := compose.WaitReady(ctx, a, compose.KindInventory, "sku-2", time.Minute); last.Status != http.StatusOK {
		t.Fatalf("service not ready: %d %s", last.Status, last.Message())
	}
	reset(t)
	done := make(chan compose.Call, 1)
	go func() { done <- compose.Request(ctx, a, compose.KindInventory, "sku-1", 8*time.Second) }()
	time.Sleep(2 * time.Second)
	gateways := []string{"rubicon-inventory-a", "gateway-1", "gateway-2"}
	if err := gw.Kill(ctx, gateways...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := gw.Start(ctx, gateways...); err != nil {
			t.Errorf("start gateways again: %v", err)
		}
		// The app shares the pod network with its sidecar and reconnects on
		// its own. A could not release sku-1, so the lock stays until the
		// lease ends: wait it out, or the next scenario on sku-1 would start
		// with both instances queued and B could get ahead of A.
		if _, last := compose.WaitReady(ctx, a, compose.KindInventory, "sku-1", lockTTL+30*time.Second); last.Status != http.StatusOK {
			t.Errorf("sku-1 is still locked: %d %s", last.Status, last.Message())
		}
	})
	call := <-done
	t.Logf("A: %d %s", call.Status, call.Message())
	if call.Status == http.StatusOK {
		t.Fatal("A's write went through with every gateway down")
	}
	qty, err := gw.SQL(ctx, "SELECT qty FROM inventory WHERE sku = 'sku-1'")
	if err != nil {
		t.Fatal(err)
	}
	if qty != "10" {
		t.Fatalf("qty of sku-1 = %s, want the initial 10", qty)
	}
	verifyClean(t)
}

// waitNewEpoch returns how long after started the key is acquired in a
// generation newer than gen; it gives up when any lease has surely ended.
func waitNewEpoch(ctx context.Context, key string, gen int64, started time.Time) time.Duration {
	for time.Since(started) < lockTTL+60*time.Second {
		if e, _, err := gw.FenceEpoch(ctx, key); err == nil && e.Generation > gen {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	return time.Since(started)
}

// TestE2E_MasterKilled checks NFR-10 for a master that dies without a word:
// the key under load is usable within 30 s.
func TestE2E_MasterKilled(t *testing.T) {
	protect(t, contracts.ModeProtect)
	reset(t)
	ctx := t.Context()
	l := startLoad(ctx, url(t, "pod-inventory-a"), url(t, "pod-inventory-b"))
	time.Sleep(5 * time.Second)
	gen, err := gw.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	master, err := gw.RedisMaster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	node := strings.Fields(master)[0]
	t.Cleanup(func() {
		// Later tests reach the master through Toxiproxy, so switch back
		// as soon as the node has become a replica.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := gw.Start(ctx, node); err != nil {
			t.Errorf("start %s: %v", node, err)
			return
		}
		for ctx.Err() == nil {
			if now, err := gw.RedisMaster(ctx); err == nil && now == master {
				time.Sleep(5 * time.Second)
				return
			}
			_, _, _ = gw.Failover(ctx, 20*time.Second)
			time.Sleep(time.Second)
		}
		t.Errorf("%s did not become the master again", node)
	})
	killed := time.Now()
	if err := gw.Kill(ctx, node); err != nil {
		t.Fatal(err)
	}
	took := waitNewEpoch(ctx, "lock:sku:sku-2", gen, killed)
	ok, failed := l.finish()
	t.Logf("%s killed, the key works again after %s; reservations: %d ok, %d failed", node, took.Round(100*time.Millisecond), ok, failed)
	if took > 30*time.Second {
		t.Errorf("the key under load was stuck for %s", took)
	}
	verifyClean(t)
}
