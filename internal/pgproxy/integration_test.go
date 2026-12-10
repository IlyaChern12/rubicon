//go:build integration

package pgproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

const (
	clientPassword = "client-secret"
	backendSecret  = "backend-secret"
	appRole        = "app_billing"
)

// pgImage can be overridden with RUBICON_TEST_PG_IMAGE, for example to
// use a registry mirror.
func pgImage() string {
	if img := os.Getenv("RUBICON_TEST_PG_IMAGE"); img != "" {
		return img
	}
	return "postgres:17.12-alpine"
}

// pgEnv is a PostgreSQL 17 container with the fence stub.
type pgEnv struct {
	admin  string // superuser DSN
	addr   string // host:port reachable from the test process
	direct string // app role DSN with the backend password
}

func startPostgres(t *testing.T) *pgEnv {
	t.Helper()
	ctx := context.Background()
	stub, err := filepath.Abs("testdata/fence_stub.sql")
	if err != nil {
		t.Fatal(err)
	}
	c, err := tcpostgres.Run(ctx, pgImage(),
		tcpostgres.WithDatabase("app"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		tcpostgres.WithInitScripts(stub),
		tcpostgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	admin, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(host, port.Port())
	return &pgEnv{
		admin:  admin,
		addr:   addr,
		direct: fmt.Sprintf("postgres://%s:%s@%s/app?sslmode=disable", appRole, backendSecret, addr),
	}
}

// proxyEnv is a running gateway in front of an upstream address.
type proxyEnv struct {
	srv        *Server
	dsn        string
	addr       string
	epochs     *fakeEpochs
	locks      *fakeLocks
	health     *fakeHealth
	violations *fakeViolations
	sink       *fakeSink
	metrics    *contracts.Metrics
	cancel     context.CancelFunc
}

func startProxy(t *testing.T, upstream, client string, opts ...proxyOpt) *proxyEnv {
	t.Helper()
	v, err := NewVerifier(clientPassword, []byte("integration-salt"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	m, err := contracts.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	env := &proxyEnv{
		epochs:     &fakeEpochs{},
		locks:      &fakeLocks{},
		health:     &fakeHealth{},
		violations: &fakeViolations{},
		sink:       &fakeSink{},
		metrics:    m,
	}
	cfg := Config{
		GatewayID: "gw-test",
		ViaSecret: []byte("via-secret"),
		Auth:      Userlist{appRole: v},
		Upstream: &PGConnector{
			Addr:        upstream,
			Credentials: StaticCredentials{appRole: backendSecret},
			DialTimeout: 5 * time.Second,
		},
		ClientID:           StaticClientID(client),
		Epochs:             env.epochs,
		Locks:              env.locks,
		Health:             env.health,
		Tables:             tablePolicy{"public.accounts": contracts.ModeProtect, "public.audit_notes": contracts.ModeObserve},
		PrecommitMinTTL:    100 * time.Millisecond,
		LockServiceTimeout: time.Second,
		Violations:         env.violations,
		Journal:            env.sink,
		Metrics:            m,
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if testing.Verbose() {
		cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	for _, o := range opts {
		o(&cfg)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	env.srv, env.cancel = srv, cancel
	env.addr = ln.Addr().String()
	env.dsn = fmt.Sprintf("postgres://%s:%s@%s/app?sslmode=disable", appRole, clientPassword, env.addr)
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		<-done
	})
	return env
}

func connect(t *testing.T, dsn string, mode pgx.QueryExecMode) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultQueryExecMode = mode
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect %s: %v", cfg.Host, err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

var execModes = []struct {
	name string
	mode pgx.QueryExecMode
}{
	{"simple", pgx.QueryExecModeSimpleProtocol},
	{"extended", pgx.QueryExecModeExec},
	{"described", pgx.QueryExecModeDescribeExec},
	{"cached", pgx.QueryExecModeCacheStatement},
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func enterCount(t *testing.T, admin *pgx.Conn) int {
	t.Helper()
	var n int
	if err := admin.QueryRow(context.Background(), "SELECT count(*) FROM fence.enter_log").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFR03_FenceEnterInEveryTransaction(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	px.epochs.set("pod-a", contracts.EpochSet{"lock:account:1": {Generation: 1, Counter: 5}})
	admin := connect(t, pg.admin, pgx.QueryExecModeSimpleProtocol)

	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			ctx := ctxT(t)
			c := connect(t, px.dsn, m.mode)
			before := enterCount(t, admin)

			// A read in autocommit is a transaction too.
			var via, client, epochs string
			if err := c.QueryRow(ctx, "SELECT current_setting('fence.via', true), current_setting('fence.client', true), current_setting('fence.epochs', true)").
				Scan(&via, &client, &epochs); err != nil {
				t.Fatal(err)
			}
			if client != "pod-a" || !VerifyVia([]byte("via-secret"), "pod-a", via) || epochs != `{"lock:account:1": "1:5"}` {
				t.Errorf("client=%q via=%q epochs=%q", client, via, epochs)
			}

			tx, err := c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM accounts").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + 1 WHERE id = $1", 1); err != nil {
				t.Fatalf("update in transaction: %v", err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if got := enterCount(t, admin) - before; got != 2 {
				t.Errorf("fence.enter ran %d times for 2 transactions", got)
			}
		})
	}

	var gen, cnt int64
	var owner string
	if err := admin.QueryRow(context.Background(), "SELECT generation, counter, owner_client FROM fence.fence_state WHERE lock_key = 'lock:account:1'").
		Scan(&gen, &cnt, &owner); err != nil {
		t.Fatal(err)
	}
	if gen != 1 || cnt != 5 || owner != "pod-a" {
		t.Errorf("fence_state = %d:%d %s", gen, cnt, owner)
	}
}

func TestFR03_SimpleQueryWithSeveralTransactions(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	admin := connect(t, pg.admin, pgx.QueryExecModeSimpleProtocol)
	c := connect(t, px.dsn, pgx.QueryExecModeSimpleProtocol)
	ctx := ctxT(t)
	before := enterCount(t, admin)

	// SELECT and the block after it share one transaction: BEGIN turns the
	// implicit block into an explicit one. The last UPDATE runs in a new
	// implicit transaction after COMMIT.
	results, err := c.PgConn().Exec(ctx,
		"SELECT 1; BEGIN; UPDATE accounts SET balance = balance + 1 WHERE id = 2; COMMIT; UPDATE accounts SET note = 'x' WHERE id = 2").ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	tags := make([]string, 0, len(results))
	for _, r := range results {
		tags = append(tags, r.CommandTag.String())
	}
	if want := "SELECT 1|BEGIN|UPDATE 1|COMMIT|UPDATE 1"; strings.Join(tags, "|") != want {
		t.Errorf("command tags %v, want %s", tags, want)
	}
	if got := enterCount(t, admin) - before; got != 2 {
		t.Errorf("fence.enter ran %d times, want 2", got)
	}
	if c.PgConn().TxStatus() != 'I' {
		t.Errorf("tx status %q", c.PgConn().TxStatus())
	}

	// BEGIN alone, then the first statement of the block gets the call.
	before = enterCount(t, admin)
	if _, err := c.Exec(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "UPDATE accounts SET balance = balance + 1 WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if got := enterCount(t, admin) - before; got != 1 {
		t.Errorf("fence.enter ran %d times, want 1", got)
	}

	// Statements that refuse transaction blocks pass untouched.
	if _, err := c.Exec(ctx, "VACUUM accounts"); err != nil && pgCode(err) != "42501" {
		t.Errorf("VACUUM: %v", err)
	}
}

func TestFR04_ViolationReportedThroughGateway(t *testing.T) {
	pg := startPostgres(t)
	pxA := startProxy(t, pg.addr, "pod-a")
	pxB := startProxy(t, pg.addr, "pod-b")
	key := contracts.LockKey("lock:account:4")
	pxA.epochs.set("pod-a", contracts.EpochSet{key: {Generation: 2, Counter: 10}})
	pxB.epochs.set("pod-b", contracts.EpochSet{key: {Generation: 2, Counter: 9}})

	for _, m := range execModes[:2] {
		t.Run(m.name, func(t *testing.T) {
			ctx := ctxT(t)
			a := connect(t, pxA.dsn, m.mode)
			b := connect(t, pxB.dsn, m.mode)
			if _, err := a.Exec(ctx, "UPDATE accounts SET balance = 1 WHERE id = 4"); err != nil {
				t.Fatal(err)
			}
			_, err := b.Exec(ctx, "UPDATE accounts SET balance = 2 WHERE id = 4")
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "40001" || !strings.HasPrefix(pgErr.Message, "rubicon:") {
				t.Fatalf("stale write: err = %v", err)
			}
			var balance int
			if err := a.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = 4").Scan(&balance); err != nil || balance != 1 {
				t.Errorf("balance = %d, %v", balance, err)
			}
		})
	}
	waitFor(t, func() bool { return len(pxB.violations.list()) >= 2 })
	v := pxB.violations.list()[0]
	if v.ClientID != "pod-b" || v.Field("reason") != contracts.ReasonStaleEpoch || v.Field("lock_key") != string(key) {
		t.Errorf("violation %+v", v)
	}

	// Equal epoch from another client is a foreign owner.
	pxB.epochs.set("pod-b", contracts.EpochSet{key: {Generation: 2, Counter: 10}})
	b := connect(t, pxB.dsn, pgx.QueryExecModeExec)
	if _, err := b.Exec(ctxT(t), "SELECT 1"); pgCode(err) != "40001" {
		t.Fatalf("foreign owner read: err = %v", err)
	}
	waitFor(t, func() bool {
		l := pxB.violations.list()
		return len(l) >= 3 && l[len(l)-1].Field("reason") == contracts.ReasonForeignOwner
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFR05_PrecommitCheck(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	key := contracts.LockKey("lock:account:5")
	px.epochs.set("pod-a", contracts.EpochSet{key: {Generation: 1, Counter: 1}})

	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			ctx := ctxT(t)
			c := connect(t, px.dsn, m.mode)
			var start int
			if err := c.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = 5").Scan(&start); err != nil {
				t.Fatal(err)
			}

			px.locks.fail(nil)
			calls := px.locks.count()
			tx, err := c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + 1 WHERE id = 5"); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("commit with held lock: %v", err)
			}
			if px.locks.count() == calls {
				t.Error("pre-commit check did not run")
			}

			px.locks.fail(&LockLostError{Key: key, Reason: LockReasonExpiring})
			tx, err = c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + 100 WHERE id = 5"); err != nil {
				t.Fatal(err)
			}
			err = tx.Commit(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "40001" || !strings.Contains(pgErr.Message, reasonPrecommitLockLost) {
				t.Fatalf("commit with lost lock: %v", err)
			}
			if c.PgConn().TxStatus() != 'I' {
				t.Errorf("tx status after refused commit %q", c.PgConn().TxStatus())
			}

			// Autocommit write is checked before it is sent.
			if _, err := c.Exec(ctx, "UPDATE accounts SET balance = balance + 1000 WHERE id = 5"); pgCode(err) != "40001" {
				t.Fatalf("autocommit write with lost lock: %v", err)
			}
			// Reads and writes to unprotected tables are not checked.
			if _, err := c.Exec(ctx, "INSERT INTO audit_notes (body) VALUES ('observe')"); err != nil {
				t.Fatalf("observe table write: %v", err)
			}

			px.locks.fail(nil)
			var end int
			if err := c.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = 5").Scan(&end); err != nil {
				t.Fatal(err)
			}
			if end != start+1 {
				t.Errorf("balance %d, want %d: a refused write was applied", end, start+1)
			}
		})
	}
	types := px.sink.types()
	var rollbacks int
	for _, ty := range types {
		if ty == contracts.EventPrecommitRollback {
			rollbacks++
		}
	}
	if rollbacks < 2*len(execModes) {
		t.Errorf("precommit_rollback events: %d", rollbacks)
	}
}

func TestNFR06_FailClosed(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	for _, m := range execModes[:2] {
		t.Run(m.name, func(t *testing.T) {
			ctx := ctxT(t)
			c := connect(t, px.dsn, m.mode)
			px.health.down.Store(true)
			defer px.health.down.Store(false)

			_, err := c.Exec(ctx, "UPDATE accounts SET balance = 0 WHERE id = 6")
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "40001" || !strings.Contains(pgErr.Message, contracts.ReasonLockServiceUnavailable) {
				t.Fatalf("protect write while Redis is down: %v", err)
			}
			var n int
			if err := c.QueryRow(ctx, "SELECT count(*) FROM accounts").Scan(&n); err != nil {
				t.Fatalf("read while Redis is down: %v", err)
			}
			if _, err := c.Exec(ctx, "INSERT INTO audit_notes (body) VALUES ('observe while down')"); err != nil {
				t.Fatalf("observe write while Redis is down: %v", err)
			}

			tx, err := c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "DELETE FROM accounts WHERE id = 6"); pgCode(err) != "40001" {
				t.Fatalf("protect write in block: %v", err)
			}
			if _, err := tx.Exec(ctx, "SELECT 1"); pgCode(err) != "25P02" {
				t.Errorf("block must be failed after the refusal, got %v", err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			px.health.down.Store(false)
			px.epochs.fail(errors.New("redis timeout"))
			if _, err := c.Exec(ctx, "UPDATE accounts SET balance = 0 WHERE id = 6"); pgCode(err) != "40001" {
				t.Errorf("protect write with failing epoch lookup: %v", err)
			}
			px.epochs.fail(nil)
			if _, err := c.Exec(ctx, "UPDATE accounts SET balance = 7 WHERE id = 6"); err != nil {
				t.Errorf("write after recovery: %v", err)
			}
		})
	}
	var failClosed int
	for _, ty := range px.sink.types() {
		if ty == contracts.EventFailClosed {
			failClosed++
		}
	}
	if failClosed == 0 {
		t.Error("no fail_closed events")
	}
}

func TestFR13_ClientCredentialsOnlyWorkOnGateway(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	ctx := ctxT(t)

	direct := fmt.Sprintf("postgres://%s:%s@%s/app?sslmode=disable", appRole, clientPassword, pg.addr)
	if c, err := pgx.Connect(ctx, direct); err == nil {
		_ = c.Close(ctx)
		t.Fatal("direct login with the service credentials succeeded")
	} else if pgCode(err) != "28P01" {
		t.Fatalf("direct login: %v", err)
	}

	wrong := strings.Replace(px.dsn, clientPassword, "nope", 1)
	if c, err := pgx.Connect(ctx, wrong); err == nil {
		_ = c.Close(ctx)
		t.Fatal("gateway accepted a wrong password")
	} else if pgCode(err) != "28P01" {
		t.Fatalf("wrong password: %v", err)
	}
	unknown := strings.Replace(px.dsn, appRole, "nobody", 1)
	if _, err := pgx.Connect(ctx, unknown); pgCode(err) != "28P01" {
		t.Fatalf("unknown role: %v", err)
	}

	c := connect(t, px.dsn, pgx.QueryExecModeExec)
	if _, err := c.Exec(ctx, "UPDATE accounts SET note = 'via gateway' WHERE id = 7"); err != nil {
		t.Fatal(err)
	}
	// Even with the backend password, a write that bypasses the gateway
	// has no fence.via and the trigger refuses it.
	leaked := connect(t, pg.direct, pgx.QueryExecModeExec)
	if _, err := leaked.Exec(ctx, "UPDATE accounts SET note = 'bypass' WHERE id = 7"); pgCode(err) != "40001" {
		t.Fatalf("write without fence.via: %v", err)
	}
}

func TestCancelRequestThroughGateway(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	c := connect(t, px.dsn, pgx.QueryExecModeExec)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Exec(ctx, "SELECT pg_sleep(20)")
	if err == nil {
		t.Fatal("pg_sleep was not canceled")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("cancel took %s", time.Since(start))
	}
}

func TestBatchPipelineCopyNotify(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	admin := connect(t, pg.admin, pgx.QueryExecModeSimpleProtocol)

	t.Run("batch", func(t *testing.T) {
		ctx := ctxT(t)
		c := connect(t, px.dsn, pgx.QueryExecModeCacheStatement)
		before := enterCount(t, admin)
		b := &pgx.Batch{}
		b.Queue("UPDATE accounts SET balance = balance + 1 WHERE id = $1", 8)
		b.Queue("SELECT balance FROM accounts WHERE id = $1", 8)
		b.Queue("UPDATE accounts SET balance = balance + 1 WHERE id = $1", 9)
		if err := c.SendBatch(ctx, b).Close(); err != nil {
			t.Fatal(err)
		}
		if got := enterCount(t, admin) - before; got != 1 {
			t.Errorf("batch is one implicit transaction, fence.enter ran %d times", got)
		}
	})

	t.Run("pipeline", func(t *testing.T) {
		ctx := ctxT(t)
		c := connect(t, px.dsn, pgx.QueryExecModeExec)
		before := enterCount(t, admin)
		p := c.PgConn().StartPipeline(ctx)
		p.SendQueryParams("UPDATE accounts SET balance = balance + 1 WHERE id = 8", nil, nil, nil, nil)
		p.SendPipelineSync()
		p.SendQueryParams("SELECT 1", nil, nil, nil, nil)
		p.SendPipelineSync()
		p.SendQueryParams("SELECT broken(", nil, nil, nil, nil)
		p.SendQueryParams("SELECT 2", nil, nil, nil, nil)
		p.SendPipelineSync()
		p.SendQueryParams("SELECT 3", nil, nil, nil, nil)
		p.SendPipelineSync()
		if err := p.Sync(); err != nil {
			t.Fatal(err)
		}
		var syncs, errs int
		for {
			res, err := p.GetResults()
			if err != nil {
				errs++
				continue
			}
			if res == nil {
				break
			}
			switch r := res.(type) {
			case *pgconn.ResultReader:
				if _, err := r.Close(); err != nil {
					errs++
				}
			case *pgconn.PipelineSync:
				syncs++
			}
			if syncs == 4 {
				break
			}
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		if syncs != 4 || errs != 1 {
			t.Errorf("syncs=%d errors=%d", syncs, errs)
		}
		if got := enterCount(t, admin) - before; got != 3 {
			t.Errorf("fence.enter committed %d times, want 3", got)
		}
	})

	t.Run("copy", func(t *testing.T) {
		ctx := ctxT(t)
		c := connect(t, px.dsn, pgx.QueryExecModeExec)
		rows := [][]any{{101, int64(1), "a"}, {102, int64(2), "b"}}
		n, err := c.CopyFrom(ctx, pgx.Identifier{"accounts"}, []string{"id", "balance", "note"}, pgx.CopyFromRows(rows))
		if err != nil || n != 2 {
			t.Fatalf("copy from: %d, %v", n, err)
		}
		simple := connect(t, px.dsn, pgx.QueryExecModeSimpleProtocol)
		var sb strings.Builder
		if _, err := simple.PgConn().CopyTo(ctx, &sb, "COPY (SELECT id FROM accounts WHERE id > 100 ORDER BY id) TO STDOUT"); err != nil {
			t.Fatal(err)
		}
		if sb.String() != "101\n102\n" {
			t.Errorf("copy to: %q", sb.String())
		}
	})

	t.Run("notify", func(t *testing.T) {
		ctx := ctxT(t)
		l := connect(t, px.dsn, pgx.QueryExecModeSimpleProtocol)
		if _, err := l.Exec(ctx, "LISTEN rubicon_test"); err != nil {
			t.Fatal(err)
		}
		n := connect(t, px.dsn, pgx.QueryExecModeExec)
		if _, err := n.Exec(ctx, "SELECT pg_notify('rubicon_test', 'hello')"); err != nil {
			t.Fatal(err)
		}
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		note, err := l.WaitForNotification(wctx)
		if err != nil || note.Payload != "hello" {
			t.Fatalf("notification %+v, %v", note, err)
		}
	})
}

func TestShutdownWaitsForOpenTransaction(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	ctx := ctxT(t)
	idle := connect(t, px.dsn, pgx.QueryExecModeExec)
	busy := connect(t, px.dsn, pgx.QueryExecModeExec)
	tx, err := busy.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE accounts SET note = 'drain' WHERE id = 10"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- px.srv.Shutdown(sctx)
	}()
	waitFor(t, func() bool { return px.srv.ActiveSessions() == 1 })
	if idle.PgConn().IsClosed() {
		// pgx notices the close only on the next use.
		t.Log("idle connection already closed")
	}
	d := net.Dialer{Timeout: time.Second}
	if _, err := d.DialContext(ctx, "tcp", px.addr); err == nil {
		t.Error("gateway still accepts connections while draining")
	}
	if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatalf("open transaction broken by drain: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit during drain: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
