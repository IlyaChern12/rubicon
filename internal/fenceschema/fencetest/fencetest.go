// Package fencetest starts PostgreSQL 17 with the fence schema for
// integration tests of any package. One Server per test binary (TestMain) is
// enough: every test gets its own database cloned from a migrated template,
// which takes milliseconds.
package fencetest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

const (
	// DefaultImage is the PostgreSQL image used unless EnvImage is set.
	DefaultImage = "postgres:17.12-alpine"
	// EnvImage overrides the image, e.g. with a registry mirror.
	EnvImage = "RUBICON_TEST_POSTGRES_IMAGE"

	// AdminUser is the superuser of the container.
	AdminUser = "postgres"
	// AdminPassword is the password of AdminUser.
	AdminPassword = "postgres"

	templateDB = "fence_template"
)

// Server is a running PostgreSQL container with a migrated template database.
type Server struct {
	container *tcpostgres.PostgresContainer
	host      string
	port      string
	seq       atomic.Int64
}

// Start runs the container and migrates the template database. Extra
// customizers are passed to testcontainers, e.g. a network with an alias for
// a PgBouncer container.
func Start(ctx context.Context, opts ...testcontainers.ContainerCustomizer) (*Server, error) {
	image := DefaultImage
	if v := os.Getenv(EnvImage); v != "" {
		image = v
	}
	base := []testcontainers.ContainerCustomizer{
		tcpostgres.WithDatabase("postgres"),
		tcpostgres.WithUsername(AdminUser),
		tcpostgres.WithPassword(AdminPassword),
		testcontainers.WithCmdArgs("-c", "max_connections=300", "-c", "fsync=off"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(2 * time.Minute)),
	}
	c, err := tcpostgres.Run(ctx, image, append(base, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("fencetest: start postgres: %w", err)
	}
	s := &Server{container: c}
	if err := s.init(ctx); err != nil {
		_ = c.Terminate(context.WithoutCancel(ctx))
		return nil, err
	}
	return s, nil
}

func (s *Server) init(ctx context.Context) error {
	host, err := s.container.Host(ctx)
	if err != nil {
		return fmt.Errorf("fencetest: container host: %w", err)
	}
	port, err := s.container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return fmt.Errorf("fencetest: container port: %w", err)
	}
	s.host, s.port = host, port.Port()

	if err := s.adminExec(ctx, "CREATE DATABASE "+templateDB); err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, s.DSN(templateDB, AdminUser, AdminPassword))
	if err != nil {
		return fmt.Errorf("fencetest: connect template: %w", err)
	}
	err = fenceschema.Migrate(ctx, pool)
	pool.Close()
	if err != nil {
		return err
	}
	return s.adminExec(ctx, "ALTER DATABASE "+templateDB+" WITH IS_TEMPLATE true")
}

// Terminate stops the container.
func (s *Server) Terminate(ctx context.Context) error {
	if err := s.container.Terminate(ctx); err != nil {
		return fmt.Errorf("fencetest: terminate postgres: %w", err)
	}
	return nil
}

// DSN returns a connection string for the database and role, reachable from
// the host running the tests.
func (s *Server) DSN(db, user, password string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     net.JoinHostPort(s.host, s.port),
		Path:     "/" + db,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// SetLogin lets a role created by the migrations log in with the password.
// Roles are cluster-wide, so this affects every database of the server.
func (s *Server) SetLogin(ctx context.Context, role, password string) error {
	return s.adminExec(ctx,
		fmt.Sprintf("ALTER ROLE %s LOGIN PASSWORD %s", pgx.Identifier{role}.Sanitize(), quoteLiteral(password)))
}

// NewDatabase creates a database with the fence schema already migrated and
// drops it when the test ends.
func (s *Server) NewDatabase(tb testing.TB) *Database {
	tb.Helper()
	return s.newDatabase(tb, "CREATE DATABASE %s TEMPLATE "+templateDB)
}

// NewEmptyDatabase creates a database without the fence schema, for tests of
// the migrations themselves.
func (s *Server) NewEmptyDatabase(tb testing.TB) *Database {
	tb.Helper()
	return s.newDatabase(tb, "CREATE DATABASE %s")
}

func (s *Server) newDatabase(tb testing.TB, stmt string) *Database {
	tb.Helper()
	ctx := tb.Context()
	name := fmt.Sprintf("t%d_%d", os.Getpid(), s.seq.Add(1))
	if err := s.adminExec(ctx, fmt.Sprintf(stmt, name)); err != nil {
		tb.Fatal(err)
	}
	d := &Database{Name: name, server: s}
	d.Admin = d.Connect(tb, AdminUser, AdminPassword)
	tb.Cleanup(func() {
		d.Admin.Close()
		if err := s.adminExec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			tb.Logf("drop database %s: %v", name, err)
		}
	})
	return d
}

func (s *Server) adminExec(ctx context.Context, stmt string) error {
	conn, err := pgx.Connect(ctx, s.DSN("postgres", AdminUser, AdminPassword))
	if err != nil {
		return fmt.Errorf("fencetest: connect as admin: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("fencetest: %s: %w", stmt, err)
	}
	return nil
}

// Database is one test database.
type Database struct {
	Name string
	// Admin is a superuser pool for setup and assertions.
	Admin  *pgxpool.Pool
	server *Server
}

// DSN returns a connection string for this database.
func (d *Database) DSN(user, password string) string {
	return d.server.DSN(d.Name, user, password)
}

// Connect opens a pool as the given role and closes it when the test ends.
func (d *Database) Connect(tb testing.TB, user, password string) *pgxpool.Pool {
	tb.Helper()
	cfg, err := pgxpool.ParseConfig(d.DSN(user, password))
	if err != nil {
		tb.Fatal(err)
	}
	cfg.MaxConns = 64
	pool, err := pgxpool.NewWithConfig(tb.Context(), cfg)
	if err != nil {
		tb.Fatal(err)
	}
	if err := pool.Ping(tb.Context()); err != nil {
		pool.Close()
		tb.Fatalf("connect %s as %s: %v", d.Name, user, err)
	}
	tb.Cleanup(pool.Close)
	return pool
}

// Querier is satisfied by pgx.Tx, *pgx.Conn and *pgxpool.Pool.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Enter emulates the gateway at the start of a transaction: it calls
// fence.enter with the client, its epochs ("g:c" by lock key) and the via
// mark.
func Enter(ctx context.Context, q Querier, client string, epochs map[string]string, via string) error {
	if epochs == nil {
		epochs = map[string]string{}
	}
	b, err := json.Marshal(epochs)
	if err != nil {
		return fmt.Errorf("fencetest: encode epochs: %w", err)
	}
	if _, err := q.Exec(ctx, contracts.FenceEnterQuery, client, string(b), via); err != nil {
		return fmt.Errorf("fencetest: fence.enter: %w", err)
	}
	return nil
}

func quoteLiteral(s string) string {
	out := []byte{'\''}
	for i := range len(s) {
		if s[i] == '\'' {
			out = append(out, '\'')
		}
		out = append(out, s[i])
	}
	return string(append(out, '\''))
}
