//go:build integration

package sqltest

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

func TestFR03_EpochRegisteredByReadOnlyTxn(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)

	err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:5"}, func(tx pgx.Tx) error {
		var b int64
		return tx.QueryRow(t.Context(), "SELECT balance FROM accounts WHERE id = 1").Scan(&b)
	})
	if err != nil {
		t.Fatal(err)
	}
	if e, o := d.state(t, keyAccount1); e != "1:5" || o != "pod-a" {
		t.Fatalf("fence_state = %s owned by %q, want 1:5 by pod-a", e, o)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.outbox_event WHERE type = 'txn_entered' AND lock_key = $1 AND epoch = '1:5' AND gateway_id = $2", keyAccount1, via); n != 1 {
		t.Fatalf("%d txn_entered events", n)
	}
}

func TestFR03_RegistrationRolledBackWithTxn(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	errAbort := errors.New("abort")
	err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:5"}, func(pgx.Tx) error { return errAbort })
	if !errors.Is(err, errAbort) {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.fence_state"); n != 0 {
		t.Fatalf("%d fence_state rows after rollback", n)
	}
}

func TestFR03_SettingsLiveForTransaction(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:5"}, func(tx pgx.Tx) error {
		var client, epochs, v string
		if err := tx.QueryRow(t.Context(),
			"SELECT current_setting('fence.client'), current_setting('fence.epochs'), current_setting('fence.via')").
			Scan(&client, &epochs, &v); err != nil {
			return err
		}
		if client != "pod-a" || epochs != `{"lock:account:1": "1:5"}` || v != via {
			t.Errorf("settings = %q %q %q", client, epochs, v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.app.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var client string
	if err := conn.QueryRow(t.Context(), "SELECT coalesce(current_setting('fence.client', true), '')").Scan(&client); err != nil {
		t.Fatal(err)
	}
	if client != "" {
		t.Fatalf("fence.client leaked out of the transaction: %q", client)
	}
}

// enterAs registers an epoch for a client in its own committed transaction.
func (d *demo) enterAs(t *testing.T, client, key, epoch string) error {
	t.Helper()
	return d.txAs(t, client, map[string]string{key: epoch}, nil)
}

func TestFR04_EnterRule(t *testing.T) {
	tests := []struct {
		name       string
		client     string
		epoch      string
		wantReason string // empty: accepted
		wantEpoch  string
		wantOwner  string
	}{
		{name: "greater epoch registers", client: "pod-a", epoch: "1:9", wantEpoch: "1:9", wantOwner: "pod-a"},
		{name: "greater generation registers", client: "pod-a", epoch: "2:1", wantEpoch: "2:1", wantOwner: "pod-a"},
		{name: "equal epoch same owner", client: "pod-b", epoch: "1:8", wantEpoch: "1:8", wantOwner: "pod-b"},
		{name: "equal epoch other owner", client: "pod-a", epoch: "1:8", wantReason: contracts.ReasonForeignOwner, wantEpoch: "1:8", wantOwner: "pod-b"},
		{name: "smaller counter", client: "pod-a", epoch: "1:7", wantReason: contracts.ReasonStaleEpoch, wantEpoch: "1:8", wantOwner: "pod-b"},
		{name: "smaller counter same owner", client: "pod-b", epoch: "1:7", wantReason: contracts.ReasonStaleEpoch, wantEpoch: "1:8", wantOwner: "pod-b"},
		{name: "smaller generation", client: "pod-a", epoch: "0:100", wantReason: contracts.ReasonStaleEpoch, wantEpoch: "1:8", wantOwner: "pod-b"},
	}
	for _, strategy := range []contracts.LockStrategy{contracts.LockStrategyRow, contracts.LockStrategyAdvisory} {
		for _, tt := range tests {
			t.Run(string(strategy)+"/"+tt.name, func(t *testing.T) {
				d := newDemo(t, contracts.ModeProtect, strategy)
				if err := d.enterAs(t, "pod-b", keyAccount1, "1:8"); err != nil {
					t.Fatal(err)
				}
				err := d.enterAs(t, tt.client, keyAccount1, tt.epoch)
				if tt.wantReason == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else {
					checkRejected(t, err, tt.wantReason, fenceschema.StageEnter)
				}
				if e, o := d.state(t, keyAccount1); e != tt.wantEpoch || o != tt.wantOwner {
					t.Fatalf("fence_state = %s by %q, want %s by %q", e, o, tt.wantEpoch, tt.wantOwner)
				}
			})
		}
	}
}

// checkRejected asserts a protect-mode rejection and returns its detail.
func checkRejected(t *testing.T, err error, reason, stage string) fenceschema.Violation {
	t.Helper()
	pgErr := pgError(t, err)
	if pgErr.Code != contracts.SQLStateSerializationFailure {
		t.Fatalf("SQLSTATE %s (%s), want 40001", pgErr.Code, pgErr.Message)
	}
	v, ok := fenceschema.ViolationFromError(err)
	if !ok {
		t.Fatalf("no violation in %q / %q", pgErr.Message, pgErr.Detail)
	}
	if v.Reason != reason || v.Stage != stage || v.Mode != contracts.ModeProtect {
		t.Fatalf("violation %+v, want reason %s at %s", v, reason, stage)
	}
	return v
}

func TestFR04_StaleWriteRejectedAndLoggedByGateway(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	gw := d.db.Connect(t, contracts.RoleGateway, rolePassword)

	// pod-a held 1:7, paused, lost the lock; pod-b took it with 1:8 and wrote.
	if err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:7"}, setBalance(t, 90)); err != nil {
		t.Fatal(err)
	}
	if err := d.txAs(t, "pod-b", map[string]string{keyAccount1: "1:8"}, setBalance(t, 50)); err != nil {
		t.Fatal(err)
	}
	err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:7"}, setBalance(t, 80))
	v := checkRejected(t, err, contracts.ReasonStaleEpoch, fenceschema.StageEnter)
	if v.LockKey != keyAccount1 || v.Epoch != "1:7" || v.RegisteredEpoch != "1:8" ||
		v.RegisteredOwner != "pod-b" || v.ClientID != "pod-a" || v.GatewayID != via || v.Type != contracts.EventWriteRejected {
		t.Fatalf("violation %+v", v)
	}
	if b := d.balance(t, 1); b != 50 {
		t.Fatalf("balance %d, the stale write was applied", b)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.fence_violation"); n != 0 {
		t.Fatalf("%d violations survived the rollback", n)
	}

	// The gateway stores the violation in its own transaction.
	var id int64
	if err := gw.QueryRow(t.Context(), fenceschema.LogViolationQuery, pgError(t, err).Detail).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, `SELECT count(*) FROM fence.fence_violation
		WHERE id = $1 AND reason = 'stale_epoch' AND stage = 'enter' AND lock_key = $2
		  AND epoch = '1:7' AND registered_epoch = '1:8' AND registered_owner = 'pod-b' AND client_id = 'pod-a'`, id, keyAccount1); n != 1 {
		t.Fatal("violation row not stored")
	}
	if n := d.count(t, `SELECT count(*) FROM fence.outbox_event
		WHERE type = 'write_rejected' AND (details->>'violation_id')::bigint = $1 AND details->>'reason' = 'stale_epoch'`, id); n != 1 {
		t.Fatal("write_rejected event not stored")
	}
}

func TestFR04_LogViolationValidatesInput(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	gw := d.db.Connect(t, contracts.RoleGateway, rolePassword)
	for _, detail := range []string{`[]`, `{"type":"lock_acquired","reason":"stale_epoch","stage":"enter"}`, `{"stage":"enter"}`} {
		var id int64
		err := gw.QueryRow(t.Context(), fenceschema.LogViolationQuery, detail).Scan(&id)
		if err == nil {
			t.Errorf("log_violation(%s) accepted", detail)
		}
	}
}

func TestFR04_StaleGenerationRejected(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, "UPDATE fence.meta SET min_generation = 3")
	checkRejected(t, d.enterAs(t, "pod-a", keyAccount1, "2:100"), contracts.ReasonStaleGeneration, fenceschema.StageEnter)
	if err := d.enterAs(t, "pod-a", keyAccount1, "3:1"); err != nil {
		t.Fatal(err)
	}
}

func TestFR07_EnterObserveRecordsAndContinues(t *testing.T) {
	d := newDemo(t, contracts.ModeObserve, contracts.LockStrategyRow)
	if err := d.txAs(t, "pod-b", map[string]string{keyAccount1: "1:8"}, setBalance(t, 50)); err != nil {
		t.Fatal(err)
	}
	if err := d.txAs(t, "pod-a", map[string]string{keyAccount1: "1:7"}, setBalance(t, 80)); err != nil {
		t.Fatalf("observe mode rejected the write: %v", err)
	}
	if b := d.balance(t, 1); b != 80 {
		t.Fatalf("balance %d, want 80", b)
	}
	// One violation from fence.enter, one from the trigger.
	if n := d.count(t, `SELECT count(*) FROM fence.fence_violation WHERE reason = 'stale_epoch' AND mode = 'observe' AND client_id = 'pod-a'`); n < 2 {
		t.Fatalf("%d observe violations, want enter and trigger", n)
	}
	if n := d.count(t, `SELECT count(*) FROM fence.outbox_event WHERE type = 'write_rejected' AND mode = 'observe'`); n < 2 {
		t.Fatalf("%d write_rejected events", n)
	}
	if e, o := d.state(t, keyAccount1); e != "1:8" || o != "pod-b" {
		t.Fatalf("observe mode changed fence_state to %s by %s", e, o)
	}
}

func TestEnterInput(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	tests := []struct {
		name   string
		client string
		epochs string
		code   string
	}{
		{"empty client", "", `{}`, "22023"},
		{"array epochs", "pod-a", `[]`, "22023"},
		{"bad epoch", "pod-a", `{"k":"x:1"}`, "22P02"},
		{"negative epoch", "pod-a", `{"k":"-1:1"}`, "22P02"},
		{"overflow", "pod-a", `{"k":"99999999999999999999:1"}`, "22P02"},
		{"null epoch", "pod-a", `{"k":null}`, "22P02"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := d.app.Exec(t.Context(), contracts.FenceEnterQuery, tt.client, tt.epochs, via)
			if pgError(t, err).Code != tt.code {
				t.Fatalf("got %v, want %s", err, tt.code)
			}
		})
	}
	// 0:0 means no epoch and registers nothing; null epochs are an empty set.
	if _, err := d.app.Exec(t.Context(), contracts.FenceEnterQuery, "pod-a", `{"k":"0:0"}`, via); err != nil {
		t.Fatal(err)
	}
	if _, err := d.app.Exec(t.Context(), contracts.FenceEnterQuery, "pod-a", nil, via); err != nil {
		t.Fatal(err)
	}
	if n := d.count(t, "SELECT count(*) FROM fence.fence_state"); n != 0 {
		t.Fatalf("%d rows registered", n)
	}
}

func TestEnterUsesMappingPolicy(t *testing.T) {
	d := newDemo(t, contracts.ModeObserve, contracts.LockStrategyAdvisory)
	var mode, strategy string
	err := d.db.Admin.QueryRow(t.Context(), "SELECT mode, strategy FROM fence.key_policy('lock:account:42')").Scan(&mode, &strategy)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "observe" || strategy != "advisory" {
		t.Fatalf("policy %s/%s", mode, strategy)
	}
	// Keys outside every mapping fall back to meta: protect, row.
	err = d.db.Admin.QueryRow(t.Context(), "SELECT mode, strategy FROM fence.key_policy('lock:account')").Scan(&mode, &strategy)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "protect" || strategy != "row" {
		t.Fatalf("default policy %s/%s", mode, strategy)
	}
	var re string
	if err := d.db.Admin.QueryRow(t.Context(), "SELECT fence.pattern_regex('lock:a.b:{id}:{x}')").Scan(&re); err != nil {
		t.Fatal(err)
	}
	if re != `^lock:a\.b:.+:.+$` {
		t.Fatalf("pattern regex %s", re)
	}
}
