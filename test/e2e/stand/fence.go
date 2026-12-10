package stand

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

// Mappings are the lock-to-table mappings of the demo services: redsync
// locks lock:sku:<sku> around the stock and its reservation journal,
// Redisson locks lock:account:<id> around the balance and the orders.
func Mappings(mode contracts.Mode) []contracts.Mapping {
	return []contracts.Mapping{
		{
			Name:           "inventory-stock",
			LockKeyPattern: "lock:sku:{sku}",
			Tables: []contracts.TableMapping{
				{Table: "public.inventory", KeyExpr: "'lock:sku:' || {row}.sku"},
				{Table: "public.reservations", KeyExpr: "'lock:sku:' || {row}.sku"},
			},
			Mode:         mode,
			LockStrategy: contracts.LockStrategyRow,
		},
		{
			Name:           "account-balance",
			LockKeyPattern: "lock:account:{id}",
			Tables: []contracts.TableMapping{
				{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"},
				{Table: "public.orders", KeyExpr: "'lock:account:' || {row}.account_id"},
			},
			Mode:         mode,
			LockStrategy: contracts.LockStrategyRow,
		},
	}
}

// ProtectSQL is the script Protect runs: what fenceschema.PublishMappings
// does in one transaction, as text for psql, because the stand does not
// publish PostgreSQL ports to the host. It also makes demo_admin, which
// resets the demo data for the checker, a member of rubicon_control: the
// triggers let service roles through, and resetting a protected table is an
// operator action, not a service write.
func ProtectSQL(mappings []contracts.Mapping, comment string) (string, error) {
	plan, err := fenceschema.Plan(mappings)
	if err != nil {
		return "", fmt.Errorf("stand: %w", err)
	}
	triggers, err := fenceschema.ProtectSQL(mappings)
	if err != nil {
		return "", fmt.Errorf("stand: %w", err)
	}
	patterns := map[string]string{}
	for _, m := range mappings {
		patterns[m.Name] = m.LockKeyPattern
	}
	var b strings.Builder
	b.WriteString("BEGIN;\n")
	b.WriteString("GRANT rubicon_control TO demo_admin;\n")
	b.WriteString("UPDATE fence.config_version SET status = 'superseded' WHERE status = 'active';\n")
	b.WriteString("WITH v AS (INSERT INTO fence.config_version (status, author, comment, applied_at) VALUES ('active', 'stand', ")
	b.WriteString(literal(comment))
	b.WriteString(", now()) RETURNING version)\n")
	b.WriteString("INSERT INTO fence.lock_mapping (config_version, name, lock_key_pattern, table_name, key_expr, mode, lock_strategy)\n")
	b.WriteString("SELECT v.version, m.* FROM v, (VALUES\n")
	for i, p := range plan {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "  (%s, %s, %s, %s, %s, %s)",
			literal(p.Mapping), literal(patterns[p.Mapping]), literal(p.Table.String()),
			literal(p.Key.Render(contracts.RowPlaceholder)), literal(string(p.Mode)), literal(string(p.Strategy)))
	}
	b.WriteString("\n) AS m(name, lock_key_pattern, table_name, key_expr, mode, lock_strategy);\n")
	b.WriteString(triggers)
	b.WriteString(";\nCOMMIT;\n")
	return b.String(), nil
}

func literal(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Protect publishes the demo mappings in mode.
func (s *Stand) Protect(ctx context.Context, mode contracts.Mode) error {
	script, err := ProtectSQL(Mappings(mode), "demo services, "+string(mode))
	if err != nil {
		return err
	}
	if _, err := s.SQL(ctx, script); err != nil {
		return fmt.Errorf("stand: publish mappings: %w", err)
	}
	return nil
}

// Unprotect drops the triggers of the demo tables and retires the active
// mappings, so that the baseline services, which write without the gateway,
// run as they would without Rubicon.
func (s *Stand) Unprotect(ctx context.Context) error {
	var tables []string
	for _, m := range Mappings(contracts.ModeProtect) {
		for _, t := range m.Tables {
			tables = append(tables, t.Table)
		}
	}
	drop, err := fenceschema.DropSQL(tables)
	if err != nil {
		return fmt.Errorf("stand: %w", err)
	}
	script := "BEGIN;\nUPDATE fence.config_version SET status = 'superseded' WHERE status = 'active';\n" + drop + ";\nCOMMIT;\n"
	if _, err := s.SQL(ctx, script); err != nil {
		return fmt.Errorf("stand: drop protection: %w", err)
	}
	return nil
}

// ViolationRow is a row of fence.fence_violation.
type ViolationRow struct {
	ID       int64
	Reason   string
	Stage    string
	Mode     string
	ClientID string
	LockKey  string
}

// Violations returns the rows of fence.fence_violation with id > after.
func (s *Stand) Violations(ctx context.Context, after int64) ([]ViolationRow, error) {
	out, err := s.SQL(ctx, fmt.Sprintf(`SELECT id, reason, stage, mode, coalesce(client_id, ''), coalesce(lock_key, '')
		FROM fence.fence_violation WHERE id > %d ORDER BY id`, after))
	if err != nil {
		return nil, err
	}
	var rows []ViolationRow
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "|")
		if len(f) != 6 {
			return nil, fmt.Errorf("stand: unexpected violation row %q", line)
		}
		id, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("stand: violation id %q: %w", f[0], err)
		}
		rows = append(rows, ViolationRow{ID: id, Reason: f[1], Stage: f[2], Mode: f[3], ClientID: f[4], LockKey: f[5]})
	}
	return rows, nil
}

// LastViolationID returns the largest id of fence.fence_violation, 0 when
// the table is empty.
func (s *Stand) LastViolationID(ctx context.Context) (int64, error) {
	return s.int(ctx, "SELECT coalesce(max(id), 0) FROM fence.fence_violation")
}

// Generation returns fence.meta.current_generation.
func (s *Stand) Generation(ctx context.Context) (int64, error) {
	return s.int(ctx, "SELECT current_generation FROM fence.meta")
}

// FenceEpoch returns the registered epoch and owner of a lock key.
func (s *Stand) FenceEpoch(ctx context.Context, key string) (contracts.Epoch, string, error) {
	out, err := s.SQL(ctx, fmt.Sprintf(
		"SELECT generation || ':' || counter, coalesce(owner_client, '') FROM fence.fence_state WHERE lock_key = %s", literal(key)))
	if err != nil {
		return contracts.Epoch{}, "", err
	}
	if out == "" {
		return contracts.Epoch{}, "", nil
	}
	ep, owner, _ := strings.Cut(out, "|")
	e, err := contracts.ParseEpoch(ep)
	if err != nil {
		return contracts.Epoch{}, "", fmt.Errorf("stand: epoch of %s: %w", key, err)
	}
	return e, owner, nil
}

func (s *Stand) int(ctx context.Context, sql string) (int64, error) {
	out, err := s.SQL(ctx, sql)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("stand: %q: %w", out, err)
	}
	return n, nil
}
