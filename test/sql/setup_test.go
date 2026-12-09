//go:build integration

package sqltest

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
)

const (
	keyAccount1 = "lock:account:1"
	keyAccount2 = "lock:account:2"
	via         = "gw-test"
)

// demo is a database with the demo tables under protection.
type demo struct {
	db  *fencetest.Database
	app *pgxpool.Pool // app_billing
}

func demoMappings(mode contracts.Mode, strategy contracts.LockStrategy) []contracts.Mapping {
	return []contracts.Mapping{
		{
			Name:           "account-balance",
			LockKeyPattern: "lock:account:{id}",
			Tables: []contracts.TableMapping{
				{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"},
				{Table: "public.orders", KeyExpr: "'lock:account:' || {row}.account_id"},
			},
			Mode:         mode,
			LockStrategy: strategy,
		},
		{
			Name:           "inventory",
			LockKeyPattern: "lock:sku:{sku}",
			Tables:         []contracts.TableMapping{{Table: "public.inventory", KeyExpr: "'lock:sku:' || {row}.sku"}},
			Mode:           mode,
			LockStrategy:   strategy,
		},
	}
}

func newDemo(t testing.TB, mode contracts.Mode, strategy contracts.LockStrategy) *demo {
	t.Helper()
	db := srv.NewDatabase(t)
	mustExec(t, db.Admin, `
		CREATE TABLE accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
		CREATE TABLE inventory (sku text PRIMARY KEY, qty integer NOT NULL CHECK (qty >= 0));
		CREATE TABLE orders (id bigserial PRIMARY KEY, account_id bigint NOT NULL, amount bigint NOT NULL);
		GRANT SELECT, INSERT, UPDATE, DELETE ON accounts, inventory, orders TO app_billing, app_inventory;
		GRANT USAGE ON SEQUENCE orders_id_seq TO app_billing, app_inventory;
		INSERT INTO accounts VALUES (1, 100), (2, 100);
		INSERT INTO inventory VALUES ('sku-1', 10);`)
	if _, err := fenceschema.PublishMappings(t.Context(), db.Admin, "test", "", demoMappings(mode, strategy)); err != nil {
		t.Fatal(err)
	}
	return &demo{db: db, app: db.Connect(t, "app_billing", rolePassword)}
}

// txAs runs one gateway-style transaction as app_billing: fence.enter with
// the client and epochs, then fn.
func (d *demo) txAs(t *testing.T, client string, epochs map[string]string, fn func(pgx.Tx) error) error {
	t.Helper()
	return inTx(t.Context(), d.app, func(tx pgx.Tx) error {
		if err := fencetest.Enter(t.Context(), tx, client, epochs, via); err != nil {
			return err
		}
		if fn == nil {
			return nil
		}
		return fn(tx)
	})
}

func (d *demo) state(t *testing.T, key string) (epoch, owner string) {
	t.Helper()
	var o *string
	err := d.db.Admin.QueryRow(t.Context(),
		"SELECT generation || ':' || counter, owner_client FROM fence.fence_state WHERE lock_key = $1", key).Scan(&epoch, &o)
	if err != nil {
		t.Fatalf("fence_state %s: %v", key, err)
	}
	if o != nil {
		owner = *o
	}
	return epoch, owner
}

func (d *demo) balance(t *testing.T, id int) int64 {
	t.Helper()
	return queryInt(t, d.db.Admin, "SELECT balance FROM accounts WHERE id = $1", id)
}

func (d *demo) count(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	return queryInt(t, d.db.Admin, sql, args...)
}

func setBalance(t *testing.T, v int64) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "UPDATE accounts SET balance = $1 WHERE id = 1", v)
		return err
	}
}
