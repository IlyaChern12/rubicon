package fenceschema

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Execer is satisfied by pgx.Tx, *pgx.Conn and *pgxpool.Pool.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Beginner is satisfied by *pgx.Conn and *pgxpool.Pool.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ApplyProtection creates or replaces the triggers of the mappings. The
// script has no parameters, so it goes out in one simple-protocol message
// and PostgreSQL runs it as one implicit transaction.
func ApplyProtection(ctx context.Context, ex Execer, mappings []contracts.Mapping) error {
	script, err := ProtectSQL(mappings)
	if err != nil {
		return err
	}
	if _, err := ex.Exec(ctx, script); err != nil {
		return fmt.Errorf("fenceschema: apply protection: %w", err)
	}
	return nil
}

// DropProtection removes the triggers from the tables.
func DropProtection(ctx context.Context, ex Execer, tables []string) error {
	script, err := DropSQL(tables)
	if err != nil {
		return err
	}
	if script == "" {
		return nil
	}
	if _, err := ex.Exec(ctx, script); err != nil {
		return fmt.Errorf("fenceschema: drop protection: %w", err)
	}
	return nil
}

// GrantApplicationRole gives an application role the only right it needs on
// the fence schema: calling fence.enter. app_billing and app_inventory get it
// from the migrations.
func GrantApplicationRole(ctx context.Context, ex Execer, role string) error {
	id := pgx.Identifier{role}.Sanitize()
	script := fmt.Sprintf("GRANT USAGE ON SCHEMA fence TO %[1]s; GRANT EXECUTE ON FUNCTION fence.enter(text, jsonb, text) TO %[1]s", id)
	if _, err := ex.Exec(ctx, script); err != nil {
		return fmt.Errorf("fenceschema: grant %s: %w", role, err)
	}
	return nil
}

// PublishMappings stores the mappings as a new active configuration version,
// marks the previous one superseded, drops the triggers of tables that are no
// longer mapped and applies the triggers of the new set, all in one
// transaction. It returns the new version.
func PublishMappings(ctx context.Context, db Beginner, author, comment string, mappings []contracts.Mapping) (int64, error) {
	plan, err := Plan(mappings)
	if err != nil {
		return 0, err
	}
	var version int64
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var previous []string
		rows, err := tx.Query(ctx, `
			SELECT lm.table_name FROM fence.lock_mapping lm
			  JOIN fence.config_version cv ON cv.version = lm.config_version
			 WHERE cv.status = 'active'`)
		if err != nil {
			return fmt.Errorf("read active mappings: %w", err)
		}
		previous, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("read active mappings: %w", err)
		}

		if _, err := tx.Exec(ctx, `UPDATE fence.config_version SET status = 'superseded' WHERE status = 'active'`); err != nil {
			return fmt.Errorf("supersede active version: %w", err)
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO fence.config_version (status, author, comment, applied_at)
			VALUES ('active', $1, $2, now()) RETURNING version`, author, comment).Scan(&version); err != nil {
			return fmt.Errorf("create config version: %w", err)
		}

		current := map[string]bool{}
		patterns := map[string]string{}
		for _, m := range mappings {
			patterns[m.Name] = m.LockKeyPattern
		}
		for _, p := range plan {
			current[p.Table.String()] = true
			if _, err := tx.Exec(ctx, `
				INSERT INTO fence.lock_mapping
				       (config_version, name, lock_key_pattern, table_name, key_expr, mode, lock_strategy)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				version, p.Mapping, patterns[p.Mapping], p.Table.String(), p.Key.Render(contracts.RowPlaceholder),
				string(p.Mode), string(p.Strategy)); err != nil {
				return fmt.Errorf("store mapping %s for %s: %w", p.Mapping, p.Table, err)
			}
		}

		var removed []string
		for _, t := range previous {
			if !current[t] {
				removed = append(removed, t)
			}
		}
		if err := DropProtection(ctx, tx, removed); err != nil {
			return err
		}
		return ApplyProtection(ctx, tx, mappings)
	})
	if err != nil {
		return 0, fmt.Errorf("fenceschema: publish mappings: %w", err)
	}
	return version, nil
}
