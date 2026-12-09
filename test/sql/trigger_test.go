//go:build integration

package sqltest

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

func TestFR13_AppRoleWithoutViaRejected(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)

	_, err := d.app.Exec(t.Context(), "UPDATE accounts SET balance = 0 WHERE id = 1")
	v := checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)
	if v.Table != "public.accounts" || v.Operation != "UPDATE" || v.Details["role"] != "app_billing" {
		t.Fatalf("violation %+v", v)
	}

	// fence.enter with an empty via is no gateway mark either.
	err = inTx(t.Context(), d.app, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), contracts.FenceEnterQuery, "pod-a", `{}`, ""); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), "INSERT INTO orders (account_id, amount) VALUES (1, 5)")
		return err
	})
	checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)

	if b := d.balance(t, 1); b != 100 {
		t.Fatalf("balance %d", b)
	}
}

func TestFR13_ObserveRecordsMissingVia(t *testing.T) {
	d := newDemo(t, contracts.ModeObserve, contracts.LockStrategyRow)
	if _, err := d.app.Exec(t.Context(), "UPDATE accounts SET balance = 0 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.fence_violation WHERE reason = 'missing_via' AND mode = 'observe'"); n != 1 {
		t.Fatalf("%d missing_via violations", n)
	}
}

func TestFR13_ServiceRolePassesWithEvent(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, "UPDATE accounts SET balance = 0 WHERE id = 1")

	// A maintenance login that is a member of rubicon_control.
	mustExec(t, d.db.Admin, `
		DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'maint') THEN
				CREATE ROLE maint LOGIN PASSWORD 'test' IN ROLE rubicon_control;
			END IF;
		END $$;
		GRANT UPDATE, SELECT ON accounts TO maint;`)
	maint := d.db.Connect(t, "maint", rolePassword)
	if _, err := maint.Exec(t.Context(), "UPDATE accounts SET balance = 1 WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, `SELECT count(*) FROM fence.outbox_event
		WHERE type = 'write_without_epoch' AND details->>'reason' = 'service_role' AND table_name = 'public.accounts'`); n != 2 {
		t.Fatalf("%d service_role events, want 2", n)
	}
}

func TestWriteWithoutEpoch(t *testing.T) {
	tests := []struct {
		name   string
		owner  string // registers 1:1 on account 1 first; empty: nobody
		client string
		mode   contracts.Mode
		reject bool
	}{
		{name: "no owner", client: "pod-a", mode: contracts.ModeProtect},
		{name: "same owner", owner: "pod-a", client: "pod-a", mode: contracts.ModeProtect},
		{name: "other owner", owner: "pod-b", client: "pod-a", mode: contracts.ModeProtect, reject: true},
		{name: "other owner observe", owner: "pod-b", client: "pod-a", mode: contracts.ModeObserve},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newDemo(t, tt.mode, contracts.LockStrategyRow)
			if tt.owner != "" {
				if err := d.enterAs(t, tt.owner, keyAccount1, "1:1"); err != nil {
					t.Fatal(err)
				}
			}
			// The client holds a lock, but not the one of account 1.
			err := d.txAs(t, tt.client, map[string]string{keyAccount2: "1:1"}, setBalance(t, 7))
			if tt.reject {
				v := checkRejected(t, err, contracts.ReasonMissingEpoch, fenceschema.StageTrigger)
				if v.RegisteredOwner != tt.owner || v.LockKey != keyAccount1 {
					t.Fatalf("violation %+v", v)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.mode == contracts.ModeObserve {
				if n := d.count(t, "SELECT count(*) FROM fence.fence_violation WHERE reason = 'missing_epoch'"); n != 1 {
					t.Fatalf("%d missing_epoch violations", n)
				}
				return
			}
			if n := d.count(t, "SELECT count(*) FROM fence.outbox_event WHERE type = 'write_without_epoch' AND lock_key = $1", keyAccount1); n != 1 {
				t.Fatalf("%d write_without_epoch events", n)
			}
		})
	}
}

func TestFR13_ForgedSettingsRejected(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	if err := d.enterAs(t, "pod-b", keyAccount1, "1:8"); err != nil {
		t.Fatal(err)
	}
	forge := func(stmts ...string) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			for _, s := range stmts {
				if _, err := tx.Exec(t.Context(), s); err != nil {
					return err
				}
			}
			return setBalance(t, 0)(tx)
		}
	}
	// A session without the gateway sets the settings itself.
	err := inTx(t.Context(), d.app, forge(
		`SELECT set_config('fence.client', 'pod-b', true)`,
		`SELECT set_config('fence.epochs', '{"lock:account:1":"1:8"}', true)`,
		`SELECT set_config('fence.via', 'gw-test', true)`))
	checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)

	// A real fence.enter, then the client claims an epoch it did not enter with.
	err = d.txAs(t, "pod-a", map[string]string{}, forge(
		`SELECT set_config('fence.epochs', '{"lock:account:1":"1:9"}', true)`))
	checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)

	// Or poses as the owner.
	err = d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:8"}, forge(
		`SELECT set_config('fence.client', 'pod-b', true)`))
	checkRejected(t, err, contracts.ReasonForeignOwner, fenceschema.StageEnter)

	// A seal copied from an earlier transaction does not fit a new one.
	var seal string
	err = d.txAs(t, "pod-b", map[string]string{keyAccount1: "1:8"}, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), "SELECT current_setting('fence.seal')").Scan(&seal)
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.app.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	err = pgx.BeginFunc(t.Context(), conn, forge(
		`SELECT set_config('fence.client', 'pod-b', true)`,
		`SELECT set_config('fence.epochs', '{"lock:account:1": "1:8"}', true)`,
		`SELECT set_config('fence.via', 'gw-test', true)`,
		"SELECT set_config('fence.seal', '"+seal+"', true)"))
	checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)

	if b := d.balance(t, 1); b != 100 {
		t.Fatalf("balance %d", b)
	}
}

func TestFR09_BeforeImageOnFirstOwnerWrite(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	epochs := map[string]string{keyAccount1: "1:3"}
	for _, v := range []int64{90, 80} {
		if err := d.txAs(t, "pod-a", epochs, setBalance(t, v)); err != nil {
			t.Fatal(err)
		}
	}
	var image string
	err := d.db.Admin.QueryRow(t.Context(), `
		SELECT row_data::text FROM fence.before_image
		 WHERE table_name = 'public.accounts' AND lock_key = $1 AND epoch = '1:3' AND operation = 'UPDATE'`, keyAccount1).Scan(&image)
	if err != nil {
		t.Fatal(err)
	}
	if image != `{"id": 1, "balance": 100}` {
		t.Fatalf("before image %s", image)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.outbox_event WHERE type = 'write_accepted' AND lock_key = $1", keyAccount1); n != 1 {
		t.Fatalf("%d write_accepted events, want one per ownership", n)
	}

	// A new owner gets its own image.
	if err := d.txAs(t, "pod-b", map[string]string{keyAccount1: "1:4"}, setBalance(t, 70)); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.before_image WHERE lock_key = $1", keyAccount1); n != 2 {
		t.Fatalf("%d before images", n)
	}
}

func TestUpdateChangingKeyChecksBothKeys(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, "INSERT INTO orders (id, account_id, amount) VALUES (1, 1, 10)")
	if err := d.enterAs(t, "pod-b", keyAccount2, "1:1"); err != nil {
		t.Fatal(err)
	}
	moveOrder := func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "UPDATE orders SET account_id = 2 WHERE id = 1")
		return err
	}

	err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:1"}, moveOrder)
	v := checkRejected(t, err, contracts.ReasonMissingEpoch, fenceschema.StageTrigger)
	if v.LockKey != keyAccount2 {
		t.Fatalf("rejected on %s, want the new key", v.LockKey)
	}

	// Moving away from a key owned by someone else is rejected too.
	if err := d.enterAs(t, "pod-a", keyAccount1, "1:1"); err != nil {
		t.Fatal(err)
	}
	err = d.txAs(t, "pod-c", map[string]string{keyAccount2: "1:2"}, moveOrder)
	v = checkRejected(t, err, contracts.ReasonMissingEpoch, fenceschema.StageTrigger)
	if v.LockKey != keyAccount1 || v.RegisteredOwner != "pod-a" {
		t.Fatalf("violation %+v", v)
	}

	if err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:1", keyAccount2: "1:3"}, moveOrder); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteChecksOldRow(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	if err := d.enterAs(t, "pod-b", keyAccount1, "1:5"); err != nil {
		t.Fatal(err)
	}
	err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:4"}, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "DELETE FROM accounts WHERE id = 1")
		return err
	})
	checkRejected(t, err, contracts.ReasonStaleEpoch, fenceschema.StageEnter)
	err = d.txAs(t, "pod-a", nil, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "DELETE FROM accounts WHERE id = 1")
		return err
	})
	checkRejected(t, err, contracts.ReasonMissingEpoch, fenceschema.StageTrigger)
	if n := d.count(t, "SELECT count(*) FROM accounts WHERE id = 1"); n != 1 {
		t.Fatal("row deleted")
	}
}

func TestCopyFromFiresTrigger(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	if err := d.enterAs(t, "pod-b", keyAccount1, "1:5"); err != nil {
		t.Fatal(err)
	}
	rows := [][]any{{int64(2), int64(1)}, {int64(1), int64(2)}}
	copyOrders := func(tx pgx.Tx) error {
		_, err := tx.CopyFrom(t.Context(), pgx.Identifier{"orders"}, []string{"account_id", "amount"}, pgx.CopyFromRows(rows))
		return err
	}

	// Without the gateway at all.
	conn, err := d.app.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Conn().CopyFrom(t.Context(), pgx.Identifier{"orders"}, []string{"account_id", "amount"}, pgx.CopyFromRows(rows))
	conn.Release()
	checkRejected(t, err, contracts.ReasonMissingVia, fenceschema.StageTrigger)

	// Through the gateway, with a stale epoch for account 1.
	err = d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:5", keyAccount2: "1:1"}, copyOrders)
	checkRejected(t, err, contracts.ReasonForeignOwner, fenceschema.StageEnter)

	if err := d.txAs(t, "pod-b", map[string]string{keyAccount1: "1:5", keyAccount2: "1:1"}, copyOrders); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM orders"); n != 2 {
		t.Fatalf("%d orders", n)
	}
}

func TestPrecommitCheckRollsBack(t *testing.T) {
	for _, mode := range []contracts.Mode{contracts.ModeProtect, contracts.ModeObserve} {
		t.Run(string(mode), func(t *testing.T) {
			d := newDemo(t, mode, contracts.LockStrategyRow)
			err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:5"}, func(tx pgx.Tx) error {
				if err := setBalance(t, 1)(tx); err != nil {
					return err
				}
				// Compaction raises the floor while the transaction runs.
				_, err := d.db.Admin.Exec(t.Context(), "UPDATE fence.meta SET min_generation = 2")
				return err
			})
			if mode == contracts.ModeObserve {
				if err != nil {
					t.Fatal(err)
				}
				if n := d.count(t, "SELECT count(*) FROM fence.fence_violation WHERE stage = 'precommit' AND reason = 'stale_generation'"); n != 1 {
					t.Fatalf("%d precommit violations", n)
				}
				return
			}
			v := checkRejected(t, err, contracts.ReasonStaleGeneration, fenceschema.StagePrecommit)
			if v.Type != contracts.EventPrecommitRollback || v.Table != "public.accounts" {
				t.Fatalf("violation %+v", v)
			}
			if b := d.balance(t, 1); b != 100 {
				t.Fatalf("balance %d after pre-commit rollback", b)
			}
		})
	}
}

func TestProtectionApplyAndDrop(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	ms := demoMappings(contracts.ModeProtect, contracts.LockStrategyRow)
	if err := fenceschema.ApplyProtection(t.Context(), d.db.Admin, ms); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if n := d.count(t, "SELECT count(*) FROM pg_trigger WHERE tgname IN ('rubicon_protect', 'rubicon_precommit')"); n != 6 {
		t.Fatalf("%d triggers", n)
	}
	if n := d.count(t, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'fence_protect' AND pg_get_userbyid(p.proowner) = 'rubicon_control'`); n != 3 {
		t.Fatalf("%d trigger functions owned by rubicon_control", n)
	}

	// Publishing a set without inventory removes its protection.
	v, err := fenceschema.PublishMappings(t.Context(), d.db.Admin, "test", "drop inventory", ms[:1])
	if err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.config_version WHERE status = 'active' AND version = $1", v); n != 1 {
		t.Fatal("new version is not active")
	}
	if _, err := d.app.Exec(t.Context(), "UPDATE inventory SET qty = 1"); err != nil {
		t.Fatalf("inventory is still protected: %v", err)
	}

	if err := fenceschema.DropProtection(t.Context(), d.db.Admin, []string{"public.accounts", "orders", "accounts"}); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'rubicon_%'"); n != 0 {
		t.Fatalf("%d triggers left", n)
	}
	if err := fenceschema.DropProtection(t.Context(), d.db.Admin, nil); err != nil {
		t.Fatal(err)
	}
}

func TestGrantApplicationRole(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, `DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_extra') THEN
			CREATE ROLE app_extra LOGIN PASSWORD 'test';
		END IF; END $$`)
	if err := fenceschema.GrantApplicationRole(t.Context(), d.db.Admin, "app_extra"); err != nil {
		t.Fatal(err)
	}
	extra := d.db.Connect(t, "app_extra", rolePassword)
	if _, err := extra.Exec(t.Context(), contracts.FenceEnterQuery, "pod-x", `{}`, via); err != nil {
		t.Fatal(err)
	}
	_, err := extra.Exec(t.Context(), "SELECT * FROM fence.fence_state")
	if pgError(t, err).Code != "42501" {
		t.Fatalf("got %v", err)
	}
}

// The golden script of the generator applies to a real database, twice.
func TestGoldenProtectScriptApplies(t *testing.T) {
	script, err := os.ReadFile("../../internal/fenceschema/testdata/golden/protect_demo.sql")
	if err != nil {
		t.Fatal(err)
	}
	db := srv.NewDatabase(t)
	mustExec(t, db.Admin, `
		CREATE SCHEMA billing;
		CREATE TABLE public.accounts (id bigint PRIMARY KEY, balance bigint);
		CREATE TABLE billing.orders (id bigint PRIMARY KEY, account_id bigint);
		CREATE TABLE public.inventory (sku text PRIMARY KEY, qty int);`)
	for range 2 {
		mustExec(t, db.Admin, string(script))
	}
	if n := queryInt(t, db.Admin, "SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'rubicon_%'"); n != 6 {
		t.Fatalf("%d triggers", n)
	}
}
