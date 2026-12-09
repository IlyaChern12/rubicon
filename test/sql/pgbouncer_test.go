//go:build integration

package sqltest

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
)

const (
	pgbouncerImage    = "edoburu/pgbouncer:v1.24.1-p1"
	envPgbouncerImage = "RUBICON_TEST_PGBOUNCER_IMAGE"
)

// One server connection per database and user: every transaction of every
// client goes through the same backend, so a setting that outlived its
// transaction would show up in the next one.
const pgbouncerIni = `[databases]
* = host=pg port=5432

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = scram-sha-256
auth_file = /etc/pgbouncer/userlist.txt
pool_mode = transaction
default_pool_size = 1
max_prepared_statements = 100
server_reset_query =
ignore_startup_parameters = extra_float_digits
`

// TestNFR04_StaleWriteRejectedThroughPgBouncer runs the FR-04 scenario
// through PgBouncer with pool_mode = transaction and the extended protocol
// with prepared statements, as pgx uses it by default.
func TestNFR04_StaleWriteRejectedThroughPgBouncer(t *testing.T) {
	ctx := t.Context()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(context.Background()) })

	pg, err := fencetest.Start(ctx, network.WithNetwork([]string{"pg"}, nw))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })
	if err := pg.SetLogin(ctx, "app_billing", rolePassword); err != nil {
		t.Fatal(err)
	}
	db := pg.NewDatabase(t)
	mustExec(t, db.Admin, `
		CREATE TABLE accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
		CREATE TABLE orders (id bigserial PRIMARY KEY, account_id bigint NOT NULL, amount bigint NOT NULL);
		GRANT SELECT, UPDATE ON accounts TO app_billing;
		INSERT INTO accounts VALUES (1, 100);`)
	if _, err := fenceschema.PublishMappings(ctx, db.Admin, "test", "", demoMappings(contracts.ModeProtect, contracts.LockStrategyRow)[:1]); err != nil {
		t.Fatal(err)
	}

	bouncerAddr := startPgbouncer(t, nw)
	pool := func() *pgxpool.Pool {
		u := url.URL{
			Scheme: "postgres", User: url.UserPassword("app_billing", rolePassword),
			Host: bouncerAddr, Path: "/" + db.Name, RawQuery: "sslmode=disable",
		}
		p, err := pgxpool.New(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	podA, podB, direct := pool(), pool(), pool()

	tx := func(p *pgxpool.Pool, client, epoch string, balance int64) error {
		return pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
			if err := fencetest.Enter(ctx, tx, client, map[string]string{keyAccount1: epoch}, via); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance, 1)
			return err
		})
	}

	if err := tx(podA, "pod-a", "1:7", 90); err != nil {
		t.Fatal(err)
	}
	if err := tx(podB, "pod-b", "1:8", 50); err != nil {
		t.Fatal(err)
	}
	checkRejected(t, tx(podA, "pod-a", "1:7", 80), contracts.ReasonStaleEpoch, fenceschema.StageEnter)

	// The next transaction on the shared backend comes without fence.enter
	// and must not inherit the settings of pod-b.
	if err := tx(podB, "pod-b", "1:8", 40); err != nil {
		t.Fatal(err)
	}
	_, err = direct.Exec(ctx, "UPDATE accounts SET balance = 0 WHERE id = 1")
	checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)

	if b := queryInt(t, db.Admin, "SELECT balance FROM accounts WHERE id = 1"); b != 40 {
		t.Fatalf("balance %d, want 40", b)
	}
}

func startPgbouncer(t *testing.T, nw *testcontainers.DockerNetwork) string {
	t.Helper()
	image := pgbouncerImage
	if v := os.Getenv(envPgbouncerImage); v != "" {
		image = v
	}
	userlist := fmt.Sprintf("%q %q\n", "app_billing", rolePassword)
	c, err := testcontainers.Run(t.Context(), image,
		network.WithNetwork([]string{"pgbouncer"}, nw),
		testcontainers.WithExposedPorts("6432/tcp"),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: strings.NewReader(pgbouncerIni), ContainerFilePath: "/etc/pgbouncer/pgbouncer.ini", FileMode: 0o644},
			testcontainers.ContainerFile{Reader: strings.NewReader(userlist), ContainerFilePath: "/etc/pgbouncer/userlist.txt", FileMode: 0o644},
		),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("6432/tcp").WithStartupTimeout(time.Minute)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	host, err := c.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(t.Context(), "6432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort(host, port.Port())
}
