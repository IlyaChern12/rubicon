//go:build integration

package snapshot_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

const rolePassword = "test"

var pg *fencetest.Server

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	if pg, err = fencetest.Start(ctx); err != nil {
		log.Fatal(err)
	}
	for _, r := range []string{contracts.RoleGateway, contracts.RoleAuditor, "app_billing"} {
		if err := pg.SetLogin(ctx, r, rolePassword); err != nil {
			log.Fatal(err)
		}
	}
	code := m.Run()
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

const lockKey = "lock:account:1"

type scenario struct {
	db  *fencetest.Database
	app *pgxpool.Pool
	gw  *pgxpool.Pool
}

func (s *scenario) write(t *testing.T, client, epoch, stmt string) error {
	t.Helper()
	ctx := t.Context()
	err := pgx.BeginFunc(ctx, s.app, func(tx pgx.Tx) error {
		if err := fencetest.Enter(ctx, tx, client, map[string]string{lockKey: epoch}, "gw-1"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, stmt)
		return err
	})
	// The gateway stores a rejection on its own connection, as pgproxy does.
	if v, ok := fenceschema.ViolationFromError(err); ok {
		detail, _ := json.Marshal(v)
		if _, lerr := s.gw.Exec(ctx, fenceschema.LogViolationQuery, detail); lerr != nil {
			t.Fatal(lerr)
		}
	}
	return err
}

// newScenario plays three owners of lock:account:1:
//   - pod-a (1:1) updates the balance, pauses, loses the lock and is
//     rejected when it comes back;
//   - pod-b (1:2) updates the balance and releases the lock;
//   - pod-c (1:3) updates the balance and inserts an order, and its lease
//     runs out before it releases the lock.
func newScenario(t *testing.T) *scenario {
	t.Helper()
	ctx := t.Context()
	db := pg.NewDatabase(t)
	if _, err := db.Admin.Exec(ctx, `
		CREATE TABLE accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
		CREATE TABLE orders (id bigserial PRIMARY KEY, account_id bigint NOT NULL, amount bigint NOT NULL);
		GRANT SELECT, INSERT, UPDATE, DELETE ON accounts, orders TO app_billing;
		GRANT USAGE ON SEQUENCE orders_id_seq TO app_billing;
		INSERT INTO accounts VALUES (1, 100);`); err != nil {
		t.Fatal(err)
	}
	mappings := []contracts.Mapping{{
		Name: "account", LockKeyPattern: "lock:account:{id}", Mode: contracts.ModeProtect, LockStrategy: contracts.LockStrategyRow,
		Tables: []contracts.TableMapping{
			{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"},
			{Table: "public.orders", KeyExpr: "'lock:account:' || {row}.account_id"},
		},
	}}
	if _, err := fenceschema.PublishMappings(ctx, db.Admin, "test", "", mappings); err != nil {
		t.Fatal(err)
	}
	s := &scenario{db: db, app: db.Connect(t, "app_billing", rolePassword), gw: db.Connect(t, contracts.RoleGateway, rolePassword)}

	if err := s.write(t, "pod-a", "1:1", "UPDATE accounts SET balance = 70 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := s.write(t, "pod-b", "1:2", "UPDATE accounts SET balance = 50 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := s.write(t, "pod-a", "1:1", "UPDATE accounts SET balance = 40 WHERE id = 1"); err == nil {
		t.Fatal("stale write of pod-a was accepted")
	}
	if _, err := s.gw.Exec(ctx, "SELECT fence.append_events($1::jsonb)",
		`[{"type":"lock_released","gateway_id":"gw-1","client_id":"pod-b","lock_key":"lock:account:1","epoch":"1:2"}]`); err != nil {
		t.Fatal(err)
	}
	if err := s.write(t, "pod-c", "1:3", "UPDATE accounts SET balance = 20 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := s.write(t, "pod-c", "1:3", "INSERT INTO orders (account_id, amount) VALUES (1, 30)"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFR09_RecoverScenario(t *testing.T) {
	s := newScenario(t)
	ctx := t.Context()
	auditor := s.db.Connect(t, contracts.RoleAuditor, rolePassword)
	// The auditor reads the journal; the current rows need read access to
	// the protected tables as well.
	if _, err := s.db.Admin.Exec(ctx, "GRANT SELECT ON accounts, orders TO rubicon_auditor"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	wins, err := snapshot.FindWindows(ctx, auditor, lockKey, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var summary []string
	for _, w := range wins {
		summary = append(summary, w.Epoch+" "+w.ClientID+" ["+strings.Join(w.Partial, ",")+"] superseded:"+w.SupersededBy)
	}
	want := []string{
		"1:1 pod-a [write_rejected,not_released] superseded:1:2",
		"1:2 pod-b [] superseded:1:3",
		"1:3 pod-c [not_released] superseded:",
	}
	if strings.Join(summary, "\n") != strings.Join(want, "\n") {
		t.Fatalf("windows:\n%s\nwant:\n%s", strings.Join(summary, "\n"), strings.Join(want, "\n"))
	}

	var buf bytes.Buffer
	if err := snapshot.RenderSQL(&buf, lockKey, wins); err != nil {
		t.Fatal(err)
	}
	golden(t, "recover_scenario.sql", buf.Bytes())

	// Applied, the script brings back the balance pod-c started from and
	// leaves the order for the operator.
	script := strings.Replace(buf.String(), "\nROLLBACK;\n", "\nCOMMIT;\n", 1)
	if _, err := s.db.Admin.Exec(ctx, script); err != nil {
		t.Fatalf("apply script: %v", err)
	}
	var balance, orders int64
	if err := s.db.Admin.QueryRow(ctx, "SELECT balance, (SELECT count(*) FROM orders) FROM accounts WHERE id = 1").Scan(&balance, &orders); err != nil {
		t.Fatal(err)
	}
	if balance != 50 || orders != 1 {
		t.Fatalf("after compensation: balance %d, orders %d", balance, orders)
	}
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the golden file:\n%s", name, got)
	}
}
