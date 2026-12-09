//go:build integration

package check_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/demo/internal/check"
	"github.com/IlyaChern12/rubicon/demo/internal/inventory"
)

// postgresImage matches deploy/compose/compose.yaml; DOCKER_HUB_REGISTRY
// works the same way as there.
func postgresImage() string {
	reg := os.Getenv("DOCKER_HUB_REGISTRY")
	if reg == "" {
		reg = "docker.io"
	}
	return reg + "/library/postgres:17.12-alpine@sha256:cc4e2396139bef278ab10859a6c70354cdf388d845381a01ca0aadce12f104c0"
}

// startDemoDB runs PostgreSQL with the stand's own init scripts, so the test
// also checks that roles, grants and tables fit what the services do.
func startDemoDB(t *testing.T) (admin, app, manual *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	initdb := filepath.Join("..", "..", "..", "deploy", "compose", "postgres", "initdb")
	pg, err := postgres.Run(ctx, postgresImage(),
		postgres.WithDatabase("demo"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres-test"),
		postgres.WithInitScripts(filepath.Join(initdb, "00-roles.sh"), filepath.Join(initdb, "10-demo-schema.sql")),
		testcontainers.WithEnv(map[string]string{
			"REPLICATION_PASSWORD":      "x",
			"RUBICON_OWNER_PASSWORD":    "x",
			"RUBICON_GATEWAY_PASSWORD":  "x",
			"RUBICON_CONTROL_PASSWORD":  "x",
			"RUBICON_EXPORTER_PASSWORD": "x",
			"RUBICON_AUDITOR_PASSWORD":  "x",
			"APP_INVENTORY_PASSWORD":    "inventory-test",
			"APP_BILLING_PASSWORD":      "x",
			"APP_MANUAL_PASSWORD":       "manual-test",
			"DEMO_ADMIN_PASSWORD":       "admin-test",
			"PGBOUNCER_AUTH_PASSWORD":   "x",
		}),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(2*time.Minute)),
	)
	testcontainers.CleanupContainer(t, pg)
	if err != nil {
		t.Fatal(err)
	}
	host, err := pg.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := pg.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	connect := func(user, password string) *pgxpool.Pool {
		pool, err := pgxpool.New(ctx, "postgres://"+user+":"+password+"@"+host+":"+port.Port()+"/demo?sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	return connect("demo_admin", "admin-test"), connect("app_inventory", "inventory-test"), connect("app_manual", "manual-test")
}

func TestStaleWriteStateIsDetected(t *testing.T) {
	ctx := context.Background()
	admin, app, _ := startDemoDB(t)

	if err := check.Reset(ctx, admin, check.Baseline{
		Inventory: map[string]int64{"sku-1": 10},
		Accounts:  map[int64]int64{42: 1000},
	}); err != nil {
		t.Fatal(err)
	}
	store := inventory.NewStore(app)
	// Two owners that both read 10 and both write: the baseline failure.
	before, err := store.ReadQty(ctx, "sku-1")
	if err != nil || before != 10 {
		t.Fatalf("ReadQty() = %d, %v", before, err)
	}
	for _, instance := range []string{"inventory-b", "inventory-a"} {
		if err := store.Reserve(ctx, "sku-1", before, instance); err != nil {
			t.Fatal(err)
		}
	}
	state, err := check.Load(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	r := check.Evaluate(state)
	if r.ByInvariant[check.StockConservation] != 1 || r.ByInvariant[check.SerialReservations] != 1 {
		t.Fatalf("report = %+v", r)
	}
	if r.Accounts != 1 || r.ByInvariant[check.BalanceConservation] != 0 {
		t.Fatalf("untouched account reported: %+v", r)
	}

	if _, err := store.ReadQty(ctx, "nope"); !errors.Is(err, inventory.ErrUnknownSKU) {
		t.Fatalf("ReadQty(nope) = %v", err)
	}
	// The application role must not be able to rewrite the baseline.
	if _, err := app.Exec(ctx, `DELETE FROM checker_baseline`); err == nil {
		t.Fatal("app_inventory can modify checker_baseline")
	}
}

func TestFencedWritesStayConsistent(t *testing.T) {
	ctx := context.Background()
	admin, _, manual := startDemoDB(t)
	if err := check.Reset(ctx, admin, check.Baseline{Inventory: map[string]int64{"sku-1": 10}}); err != nil {
		t.Fatal(err)
	}
	store := inventory.NewStore(manual)
	// B holds token 2 and writes first; A, still holding token 1 from before
	// its pause, writes from the same read and must change nothing.
	if err := store.ReserveFenced(ctx, "sku-1", 10, 2, "manual-b"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveFenced(ctx, "sku-1", 10, 1, "manual-a"); !errors.Is(err, inventory.ErrStaleToken) {
		t.Fatalf("stale write = %v, want ErrStaleToken", err)
	}
	state, err := check.Load(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if r := check.Evaluate(state); r.Violations != 0 {
		t.Fatalf("report = %+v", r)
	}
}
