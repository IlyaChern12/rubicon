//go:build integration

package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/config"
	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
	"github.com/IlyaChern12/rubicon/internal/pgproxy"
)

const (
	appRole         = "app_billing"
	backendPassword = "billing-backend"
	clientPassword  = "billing-client"
	gatewayPassword = "gateway-service"
	lockTTL         = 800 * time.Millisecond
)

var (
	pgServer  *fencetest.Server
	redisAddr string
)

// TestMain starts one PostgreSQL with the real fence migrations and one
// Redis for the whole package; every test gets its own database.
func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	pgServer, err = fencetest.Start(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for role, pwd := range map[string]string{appRole: backendPassword, contracts.RoleGateway: gatewayPassword} {
		if err := pgServer.SetLogin(ctx, role, pwd); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	image := "redis:7.4-alpine"
	if v := os.Getenv("RUBICON_TEST_REDIS_IMAGE"); v != "" {
		image = v
	}
	rc, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{"6379/tcp"},
			Cmd:          []string{"redis-server", "--save", "", "--appendonly", "no", "--maxmemory-policy", "noeviction"},
			WaitingFor:   wait.ForLog("Ready to accept connections").WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		_ = pgServer.Terminate(ctx)
		os.Exit(1)
	}
	host, _ := rc.Host(ctx)
	port, _ := rc.MappedPort(ctx, "6379/tcp")
	if host == "localhost" {
		host = "127.0.0.1"
	}
	redisAddr = net.JoinHostPort(host, port.Port())

	code := m.Run()
	_ = rc.Terminate(ctx)
	_ = pgServer.Terminate(ctx)
	os.Exit(code)
}

// setupDatabase creates the accounts table of the billing demo and
// publishes a mapping for it.
func setupDatabase(t *testing.T, mode contracts.Mode) *fencetest.Database {
	t.Helper()
	db := pgServer.NewDatabase(t)
	ctx := t.Context()
	if _, err := db.Admin.Exec(ctx, `
		CREATE TABLE public.accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
		INSERT INTO public.accounts VALUES (1, 1000);
		GRANT USAGE ON SCHEMA public TO app_billing;
		GRANT SELECT, UPDATE ON public.accounts TO app_billing;
		GRANT SELECT, TRIGGER ON public.accounts TO rubicon_control`); err != nil {
		t.Fatal(err)
	}
	publish(t, db, mode)
	return db
}

func publish(t *testing.T, db *fencetest.Database, mode contracts.Mode) {
	t.Helper()
	_, err := fenceschema.PublishMappings(t.Context(), db.Admin, "test", string(mode), []contracts.Mapping{{
		Name:           "account-balance",
		LockKeyPattern: "lock:account:{id}",
		Tables:         []contracts.TableMapping{{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"}},
		Mode:           mode,
		LockStrategy:   contracts.LockStrategyRow,
	}})
	if err != nil {
		t.Fatal(err)
	}
}

// startGateway runs a sidecar gateway for one client in the test process.
func startGateway(t *testing.T, db *fencetest.Database, client string, mutate ...func(*config.Config)) *Gateway {
	t.Helper()
	cfg := config.Default()
	cfg.GatewayID = "gw-" + client
	cfg.Listeners.Redis.Addr = "127.0.0.1:0"
	cfg.Listeners.Postgres.Addr = "127.0.0.1:0"
	cfg.Upstream.Redis.Mode = config.RedisModeDirect
	cfg.Upstream.Redis.Addrs = []string{redisAddr}
	cfg.Upstream.Redis.GenerationPollInterval = 200 * time.Millisecond
	host, port := pgHostPort(t, db)
	cfg.Upstream.Postgres.Addr = net.JoinHostPort(host, port)
	cfg.Upstream.Postgres.Database = db.Name
	cfg.Upstream.Postgres.ServicePassword = gatewayPassword
	cfg.ClientIdentity.ClientID = client
	cfg.Limits.ShutdownTimeout = 2 * time.Second
	for _, f := range mutate {
		f(&cfg)
	}
	// Validate would refuse three listeners on 127.0.0.1:0; Run binds the
	// ops listener passed to it anyway.
	set, err := LoadSettings(
		[]string{EnvClientPasswordPfx + "APP_BILLING=x", EnvBackendPasswordPfx + "APP_BILLING=x", EnvPolicyRefresh + "=x"},
		func(k string) (string, bool) {
			switch k {
			case EnvClientPasswordPfx + "APP_BILLING":
				return clientPassword, true
			case EnvBackendPasswordPfx + "APP_BILLING":
				return backendPassword, true
			case EnvPolicyRefresh:
				return "200ms", true
			}
			return "", false
		})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})).With("gw", client)
	}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := New(ctx, cfg, set, Options{Logger: log})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ops, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx, ops) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("gateway %s: %v", client, err)
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for !g.Live() {
		if time.Now().After(deadline) {
			t.Fatalf("gateway %s did not open its listeners", client)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return g
}

func pgHostPort(t *testing.T, db *fencetest.Database) (string, string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(db.DSN("x", "x"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Host, fmt.Sprint(cfg.Port)
}

// client is a service instance talking only to its gateway.
type client struct {
	rs   *redsync.Redsync
	conn *pgx.Conn
}

func newClient(t *testing.T, g *Gateway, db *fencetest.Database) *client {
	t.Helper()
	ra, pa := g.Addrs()
	rdb := redis.NewClient(&redis.Options{Addr: ra.String()})
	t.Cleanup(func() { _ = rdb.Close() })
	conn, err := pgx.Connect(t.Context(), fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", appRole, clientPassword, pa, db.Name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return &client{rs: redsync.New(goredis.NewPool(rdb)), conn: conn}
}

func (c *client) lock(t *testing.T) *redsync.Mutex {
	t.Helper()
	m := c.rs.NewMutex("lock:account:1", redsync.WithExpiry(lockTTL), redsync.WithTries(50), redsync.WithRetryDelay(50*time.Millisecond))
	if err := m.LockContext(t.Context()); err != nil {
		t.Fatalf("lock: %v", err)
	}
	return m
}

func (c *client) debit(ctx context.Context, before int64) error {
	return pgx.BeginFunc(ctx, c.conn, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE accounts SET balance = $1 WHERE id = 1`, before-100)
		return err
	})
}

func violations(t *testing.T, db *fencetest.Database) (n int, reason string) {
	t.Helper()
	err := db.Admin.QueryRow(t.Context(),
		`SELECT count(*), coalesce(max(reason), '') FROM fence.fence_violation`).Scan(&n, &reason)
	if err != nil {
		t.Fatal(err)
	}
	return n, reason
}

func waitViolations(t *testing.T, db *fencetest.Database, want int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, reason := violations(t, db)
		if n >= want {
			return reason
		}
		if time.Now().After(deadline) {
			t.Fatalf("fence_violation has %d rows, want %d", n, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// staleWrite runs the target scenario on two sidecar gateways: A takes the
// lock and stalls past its TTL, B takes it and writes, A writes last.
func staleWrite(t *testing.T, db *fencetest.Database) (errA error) {
	t.Helper()
	ctx := t.Context()
	gwA, gwB := startGateway(t, db, "billing-a"), startGateway(t, db, "billing-b")
	a, b := newClient(t, gwA, db), newClient(t, gwB, db)
	waitPolicy(t, gwA, gwB)

	var before int64
	ma := a.lock(t)
	if err := a.conn.QueryRow(ctx, `SELECT balance FROM accounts WHERE id = 1`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	time.Sleep(lockTTL + 300*time.Millisecond)

	mb := b.lock(t)
	if err := b.debit(ctx, before); err != nil {
		t.Fatalf("B writes under its lock: %v", err)
	}
	if ok, err := mb.UnlockContext(ctx); !ok || err != nil {
		t.Fatalf("B unlock: %v %v", ok, err)
	}
	errA = a.debit(ctx, before)
	if ok, _ := ma.UnlockContext(ctx); ok {
		t.Fatal("A's lock should have expired")
	}
	return errA
}

func waitPolicy(t *testing.T, gws ...*Gateway) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, g := range gws {
		for g.policy.Version() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("policy not loaded")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestFR04_GatewayRejectsStaleWrite(t *testing.T) {
	db := setupDatabase(t, contracts.ModeProtect)
	errA := staleWrite(t, db)
	var pgErr *pgconn.PgError
	if !errors.As(errA, &pgErr) || pgErr.Code != contracts.SQLStateSerializationFailure ||
		!strings.HasPrefix(pgErr.Message, contracts.ErrorMessagePrefix) {
		t.Fatalf("A's stale write: want 40001 rubicon:, got %v", errA)
	}
	if reason := waitViolations(t, db, 1); reason != contracts.ReasonMissingEpoch {
		t.Fatalf("violation reason = %q, want %s", reason, contracts.ReasonMissingEpoch)
	}
	var balance int64
	if err := db.Admin.QueryRow(t.Context(), `SELECT balance FROM accounts WHERE id = 1`).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != 900 {
		t.Fatalf("balance = %d, want 900: only B's debit may apply", balance)
	}
}

func TestFR07_ObserveAcceptsAndRecords(t *testing.T) {
	db := setupDatabase(t, contracts.ModeObserve)
	if err := staleWrite(t, db); err != nil {
		t.Fatalf("observe mode must accept the write: %v", err)
	}
	if reason := waitViolations(t, db, 1); reason != contracts.ReasonMissingEpoch {
		t.Fatalf("violation reason = %q", reason)
	}
}

// TestFR03_EpochRegisteredThroughGateway checks that a write under a held
// lock registers the epoch the Lua acquire returned.
func TestFR03_EpochRegisteredThroughGateway(t *testing.T) {
	db := setupDatabase(t, contracts.ModeProtect)
	g := startGateway(t, db, "billing-a")
	c := newClient(t, g, db)
	waitPolicy(t, g)
	m := c.lock(t)
	if err := c.debit(t.Context(), 1000); err != nil {
		t.Fatal(err)
	}
	_, _ = m.UnlockContext(t.Context())
	var owner string
	var gen, cnt int64
	err := db.Admin.QueryRow(t.Context(),
		`SELECT owner_client, generation, counter FROM fence.fence_state WHERE lock_key = 'lock:account:1'`).Scan(&owner, &gen, &cnt)
	if err != nil {
		t.Fatal(err)
	}
	if owner != "billing-a" || gen < 1 || cnt < 1 {
		t.Fatalf("fence_state = %s %d:%d", owner, gen, cnt)
	}
	if g.Health().Generation() != gen {
		t.Fatalf("generation %d in fence_state, gateway has %d", gen, g.Health().Generation())
	}
}

// TestFR13_ServiceCredentialsDoNotOpenDatabase: the password the service
// knows is the gateway's; PostgreSQL rejects it.
func TestFR13_ServiceCredentialsDoNotOpenDatabase(t *testing.T) {
	db := setupDatabase(t, contracts.ModeProtect)
	_, err := pgx.Connect(t.Context(), db.DSN(appRole, clientPassword))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Fatalf("direct login with the service password: %v", err)
	}
	// With the backend password leaked, a write without the gateway mark is
	// still refused by the trigger.
	conn, err := pgx.Connect(t.Context(), db.DSN(appRole, backendPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(t.Context(), `UPDATE accounts SET balance = 0 WHERE id = 1`)
	v, ok := fenceschema.ViolationFromError(err)
	if !ok || v.Reason != contracts.ReasonMissingVia {
		t.Fatalf("write without the gateway: %v", err)
	}
}

func TestReadyAndMetrics(t *testing.T) {
	db := setupDatabase(t, contracts.ModeProtect)
	g := startGateway(t, db, "billing-a")
	waitPolicy(t, g)
	if !g.Ready() {
		t.Fatal("gateway with all storages up must be ready")
	}
	if g.policy.Tables() != 1 || g.policy.Version() == 0 {
		t.Fatalf("policy: %d tables, version %d", g.policy.Tables(), g.policy.Version())
	}
	if mode, ok := g.policy.TableMode("public.accounts"); !ok || mode != contracts.ModeProtect {
		t.Fatalf("accounts mode = %q %v", mode, ok)
	}
	var _ pgproxy.TablePolicy = g.policy
}
