//go:build integration

package pgproxy

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// pgbouncerScript installs PgBouncer from the Alpine repository into the
// PostgreSQL image, so the test needs no extra image from a registry.
const pgbouncerScript = `set -e
apk add --no-cache pgbouncer >/dev/null
mkdir -p /etc/pgbouncer
cat > /etc/pgbouncer/pgbouncer.ini <<'INI'
[databases]
app = host=pg port=5432 dbname=app
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = scram-sha-256
auth_file = /etc/pgbouncer/userlist.txt
pool_mode = transaction
max_prepared_statements = 100
default_pool_size = 2
ignore_startup_parameters = extra_float_digits
INI
echo '"app_billing" "backend-secret"' > /etc/pgbouncer/userlist.txt
chown -R postgres /etc/pgbouncer
exec gosu postgres pgbouncer /etc/pgbouncer/pgbouncer.ini`

// startPgBouncer runs PostgreSQL and PgBouncer in transaction mode on one
// Docker network and returns the PgBouncer address and the superuser DSN.
func startPgBouncer(t *testing.T) (bouncer, admin string) {
	t.Helper()
	ctx := context.Background()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupNetwork(t, nw)
	stub, err := filepath.Abs("testdata/fence_stub.sql")
	if err != nil {
		t.Fatal(err)
	}
	pgc, err := tcpostgres.Run(ctx, pgImage(),
		tcpostgres.WithDatabase("app"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		tcpostgres.WithInitScripts(stub),
		tcpostgres.BasicWaitStrategies(),
		network.WithNetwork([]string{"pg"}, nw),
	)
	testcontainers.CleanupContainer(t, pgc)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	admin, err = pgc.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	bc, err := testcontainers.Run(ctx, pgImage(),
		testcontainers.WithEntrypoint("sh", "-c", pgbouncerScript),
		testcontainers.WithExposedPorts("6432/tcp"),
		network.WithNetwork([]string{"pgbouncer"}, nw),
		testcontainers.WithWaitStrategy(wait.ForLog("process up").WithStartupTimeout(2*time.Minute)),
	)
	testcontainers.CleanupContainer(t, bc)
	if err != nil {
		t.Fatalf("start pgbouncer: %v", err)
	}
	host, err := bc.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := bc.MappedPort(ctx, "6432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort(host, port.Port()), admin
}

func TestNFR04_PgBouncerTransactionMode(t *testing.T) {
	bouncer, adminDSN := startPgBouncer(t)
	pxA := startProxy(t, bouncer, "pod-a")
	pxB := startProxy(t, bouncer, "pod-b")
	admin := connect(t, adminDSN, pgx.QueryExecModeSimpleProtocol)
	key := contracts.LockKey("lock:account:3")
	pxA.epochs.set("pod-a", contracts.EpochSet{key: {Generation: 1, Counter: 2}})
	pxB.epochs.set("pod-b", contracts.EpochSet{key: {Generation: 1, Counter: 1}})

	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			ctx := ctxT(t)
			// More client connections than server connections in the pool,
			// so transactions of different clients share backends.
			conns := make([]*pgx.Conn, 4)
			for i := range conns {
				conns[i] = connect(t, pxA.dsn, m.mode)
			}
			before := enterCount(t, admin)
			for i := range 3 {
				for _, c := range conns {
					tx, err := c.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					var via string
					if err := tx.QueryRow(ctx, "SELECT current_setting('fence.via', true)").Scan(&via); err != nil || via == "" {
						t.Fatalf("round %d: via %q, %v", i, via, err)
					}
					if _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + 1 WHERE id = $1", 3); err != nil {
						t.Fatalf("round %d: %v", i, err)
					}
					if err := tx.Commit(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := enterCount(t, admin) - before; got != 12 {
				t.Errorf("fence.enter ran %d times for 12 transactions", got)
			}
			// FR-04 scenario through PgBouncer: the stale client is refused.
			b := connect(t, pxB.dsn, m.mode)
			if _, err := b.Exec(ctx, "UPDATE accounts SET balance = 0 WHERE id = 3"); pgCode(err) != "40001" {
				t.Fatalf("stale write through PgBouncer: %v", err)
			}
			// Settings of fence.enter are transaction-local and do not leak to
			// the next transaction on the same backend.
			var leaked string
			if err := admin.QueryRow(ctx, "SELECT coalesce(current_setting('fence.via', true), '')").Scan(&leaked); err != nil || leaked != "" {
				t.Errorf("fence.via leaked: %q %v", leaked, err)
			}
		})
	}
}

// TestPgbenchThroughGateway compares pgbench directly and through the
// gateway. It takes about a minute, so it runs only with RUBICON_PGBENCH=1;
// the numbers go to the package README.
func TestPgbenchThroughGateway(t *testing.T) {
	if os.Getenv("RUBICON_PGBENCH") == "" {
		t.Skip("set RUBICON_PGBENCH=1 to run pgbench")
	}
	pg := startPostgres(t)
	pv, err := NewVerifier("postgres", []byte("bench-salt"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	px := startProxy(t, pg.addr, "pod-bench", func(c *Config) {
		c.Auth = Userlist{"postgres": pv}
		c.Upstream = &PGConnector{Addr: pg.addr, Credentials: StaticCredentials{"postgres": "postgres"}, DialTimeout: 5 * time.Second}
	})
	_, proxyPort, _ := net.SplitHostPort(px.addr)
	_, pgPort, _ := net.SplitHostPort(pg.addr)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	run := func(args ...string) string {
		t.Helper()
		c, err := testcontainers.Run(ctx, pgImage(),
			testcontainers.WithEntrypoint("pgbench"),
			testcontainers.WithCmd(args...),
			testcontainers.WithEnv(map[string]string{"PGPASSWORD": "postgres"}),
			testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
				hc.ExtraHosts = append(hc.ExtraHosts, "host.docker.internal:host-gateway")
			}),
			testcontainers.WithWaitStrategy(wait.ForExit().WithExitTimeout(5*time.Minute)),
		)
		testcontainers.CleanupContainer(t, c)
		if err != nil {
			t.Fatalf("pgbench %v: %v", args, err)
		}
		logs, err := c.Logs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(logs)
		return string(out)
	}
	conn := func(port string) []string {
		return []string{"-h", "host.docker.internal", "-p", port, "-U", "postgres"}
	}
	run(append(conn(pgPort), "-i", "-s", "10", "app")...)
	tps := regexp.MustCompile(`tps = ([0-9.]+)`)
	lat := regexp.MustCompile(`latency average = ([0-9.]+) ms`)
	for _, w := range []struct {
		name string
		args []string
	}{
		{"select-only simple", []string{"-S", "-M", "simple"}},
		{"select-only extended", []string{"-S", "-M", "extended"}},
		{"tpcb-like simple", []string{"-M", "simple"}},
		{"tpcb-like extended", []string{"-M", "extended"}},
	} {
		for _, target := range []struct{ name, port string }{{"direct", pgPort}, {"gateway", proxyPort}} {
			args := append(conn(target.port), w.args...)
			args = append(args, "-c", "8", "-j", "4", "-T", "15", "app")
			out := run(args...)
			m1, m2 := tps.FindStringSubmatch(out), lat.FindStringSubmatch(out)
			if m1 == nil || m2 == nil {
				t.Fatalf("%s %s: no result in\n%s", w.name, target.name, out)
			}
			t.Logf("PGBENCH | %s | %s | tps %s | latency %s ms", w.name, target.name, m1[1], m2[1])
		}
	}
}
