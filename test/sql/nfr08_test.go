//go:build integration

package sqltest

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// TestNFR08_RolePrivileges checks what each role may and may not do with the
// fence schema. Denials must be permission errors (42501), not anything that
// could be mistaken for a passing check.
func TestNFR08_RolePrivileges(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, `
		INSERT INTO fence.fence_state (lock_key, generation, counter, owner_client) VALUES ('k', 1, 1, 'pod-a');
		INSERT INTO fence.outbox_event (type, gateway_id) VALUES ('lock_acquired', 'gw');`)

	tests := []struct {
		role  string
		sql   string
		allow bool
	}{
		{"app_billing", "UPDATE fence.fence_state SET counter = 99", false},
		{"app_billing", "INSERT INTO fence.fence_state (lock_key) VALUES ('x')", false},
		{"app_billing", "DELETE FROM fence.fence_state", false},
		{"app_billing", "SELECT * FROM fence.fence_state", false},
		{"app_billing", "SELECT * FROM fence.outbox_event", false},
		{"app_billing", "UPDATE fence.meta SET min_generation = 0", false},
		{"app_billing", "SELECT fence.next_generation('r')", false},
		{"app_billing", "SELECT fence.compact('1 day')", false},
		{"app_billing", `SELECT fence.log_violation('{"reason":"stale_epoch","stage":"enter"}')`, false},
		{"app_billing", "SELECT fence.check_write('public.accounts', 'observe', 'row', 'UPDATE', ARRAY['k'], NULL)", false},
		{"app_billing", "SELECT fence.apply_epoch('k', 9, 9, 'pod-x', 'row')", false},
		{"app_billing", "CREATE TABLE fence.evil (id int)", false},
		{"app_billing", "CREATE FUNCTION fence_protect.evil() RETURNS int LANGUAGE sql RETURN 1", false},
		{"app_billing", "SELECT fence.enter('pod-a', '{}', 'gw')", true},
		{"app_inventory", "UPDATE fence.fence_state SET counter = 99", false},
		{"app_inventory", "SELECT fence.enter('pod-a', '{}', 'gw')", true},

		{contracts.RoleAuditor, "SELECT count(*) FROM fence.outbox_event", true},
		{contracts.RoleAuditor, "SELECT count(*) FROM fence.fence_violation", true},
		{contracts.RoleAuditor, "SELECT count(*) FROM fence.before_image", true},
		{contracts.RoleAuditor, "UPDATE fence.outbox_event SET exported_at = now()", false},
		{contracts.RoleAuditor, "DELETE FROM fence.fence_violation", false},
		{contracts.RoleAuditor, "SELECT * FROM fence.fence_state", false},

		{contracts.RoleExporter, "UPDATE fence.outbox_event SET exported_at = now()", true},
		{contracts.RoleExporter, "UPDATE fence.outbox_event SET details = '{}'", false},
		{contracts.RoleExporter, "DELETE FROM fence.outbox_event", false},

		{contracts.RoleGateway, "SELECT fence.next_generation('r')", true},
		{contracts.RoleGateway, "SELECT * FROM fence.meta", true},
		{contracts.RoleGateway, "UPDATE fence.fence_state SET counter = 99", false},
		{contracts.RoleGateway, "SELECT fence.compact('1 day')", false},

		{contracts.RoleControl, "SELECT count(*) FROM fence.fence_state", true},
		{contracts.RoleControl, "SELECT fence.compact('1 day')", true},
		{contracts.RoleControl, "UPDATE fence.fence_state SET counter = 99", false},
		{contracts.RoleControl, "SELECT fence.next_generation('r')", false},
	}
	pools := map[string]*pgxpool.Pool{}
	for _, tt := range tests {
		if pools[tt.role] == nil {
			pools[tt.role] = d.db.Connect(t, tt.role, rolePassword)
		}
	}
	for _, tt := range tests {
		t.Run(tt.role+": "+tt.sql, func(t *testing.T) {
			_, err := pools[tt.role].Exec(t.Context(), tt.sql)
			if tt.allow {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if code := pgError(t, err).Code; code != "42501" {
				t.Fatalf("SQLSTATE %s (%v), want 42501", code, err)
			}
		})
	}
	if n := queryInt(t, d.db.Admin, "SELECT counter FROM fence.fence_state WHERE lock_key = 'k'"); n != 1 {
		t.Fatalf("fence_state changed to %d", n)
	}
}
