//go:build integration

package sqltest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
)

// Password of every role in these tests; the container is private to the run.
const rolePassword = "test"

var loginRoles = []string{
	"app_billing", "app_inventory", contracts.RoleGateway, contracts.RoleControl,
	contracts.RoleExporter, contracts.RoleAuditor,
}

// srv is set once in TestMain and only read afterwards.
var srv *fencetest.Server

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	s, err := fencetest.Start(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := s.Terminate(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	for _, r := range loginRoles {
		if err := s.SetLogin(ctx, r, rolePassword); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	srv = s
	return m.Run()
}

// pgError returns the PostgreSQL error inside err, failing the test if there
// is none.
func pgError(t *testing.T, err error) *pgconn.PgError {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("want a PostgreSQL error, got %v", err)
	}
	return pgErr
}

func mustExec(t testing.TB, q fencetest.Querier, sql string, args ...any) {
	t.Helper()
	if _, err := q.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func queryInt(t testing.TB, pool *pgxpool.Pool, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// inTx runs fn in a transaction of pool and commits it when fn succeeds.
func inTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, fn)
}
