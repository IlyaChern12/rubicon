package check

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// DB is the subset of pgx used here; *pgx.Conn and *pgxpool.Pool satisfy it.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Reset clears the journals and sets the stock and balances of b, recording
// them as the baseline of the next Verify. It needs the demo_admin role:
// the application roles cannot touch checker_baseline.
func Reset(ctx context.Context, db DB, b Baseline) error {
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		stmts := []string{
			`TRUNCATE reservations, orders RESTART IDENTITY`,
			`DELETE FROM checker_baseline`,
		}
		for _, s := range stmts {
			if _, err := tx.Exec(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", s, err)
			}
		}
		for sku, qty := range b.Inventory {
			if _, err := tx.Exec(ctx,
				`INSERT INTO inventory (sku, qty, version) VALUES ($1, $2, 0)
				 ON CONFLICT (sku) DO UPDATE SET qty = EXCLUDED.qty, version = 0`, sku, qty); err != nil {
				return fmt.Errorf("reset sku %s: %w", sku, err)
			}
			if err := putBaseline(ctx, tx, "inventory", sku, qty); err != nil {
				return err
			}
		}
		for id, balance := range b.Accounts {
			if _, err := tx.Exec(ctx,
				`INSERT INTO accounts (id, balance) VALUES ($1, $2)
				 ON CONFLICT (id) DO UPDATE SET balance = EXCLUDED.balance`, id, balance); err != nil {
				return fmt.Errorf("reset account %d: %w", id, err)
			}
			if err := putBaseline(ctx, tx, "account", strconv.FormatInt(id, 10), balance); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("reset: %w", err)
	}
	return nil
}

func putBaseline(ctx context.Context, tx pgx.Tx, kind, key string, initial int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO checker_baseline (kind, key, initial) VALUES ($1, $2, $3)`, kind, key, initial)
	if err != nil {
		return fmt.Errorf("baseline %s %s: %w", kind, key, err)
	}
	return nil
}

const (
	stockQuery = `
SELECT b.key, b.initial, i.qty, COALESCE(r.n, 0)
FROM checker_baseline b
JOIN inventory i ON i.sku = b.key
LEFT JOIN (SELECT sku, count(*) AS n FROM reservations GROUP BY sku) r ON r.sku = b.key
WHERE b.kind = 'inventory'
ORDER BY b.key`

	duplicatesQuery = `
SELECT sku, qty_before, count(*)
FROM reservations
GROUP BY sku, qty_before
HAVING count(*) > 1
ORDER BY sku, qty_before`

	accountsQuery = `
SELECT a.id, b.initial, a.balance, COALESCE(o.total, 0), COALESCE(o.n, 0)
FROM checker_baseline b
JOIN accounts a ON a.id = b.key::bigint
LEFT JOIN (SELECT account_id, sum(amount)::bigint AS total, count(*) AS n FROM orders GROUP BY account_id) o
  ON o.account_id = a.id
WHERE b.kind = 'account'
ORDER BY a.id`
)

// Load reads the post-run state in one repeatable-read snapshot, so a
// service still writing cannot make the journal and the rows disagree.
func Load(ctx context.Context, db DB) (State, error) {
	var s State
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		if s.Stock, err = collect(ctx, tx, stockQuery, func(r pgx.CollectableRow) (StockRow, error) {
			var x StockRow
			return x, r.Scan(&x.SKU, &x.Initial, &x.Qty, &x.Reservations)
		}); err != nil {
			return err
		}
		if s.Duplicates, err = collect(ctx, tx, duplicatesQuery, func(r pgx.CollectableRow) (DuplicateRead, error) {
			var x DuplicateRead
			return x, r.Scan(&x.SKU, &x.QtyBefore, &x.Count)
		}); err != nil {
			return err
		}
		s.Accounts, err = collect(ctx, tx, accountsQuery, func(r pgx.CollectableRow) (AccountRow, error) {
			var x AccountRow
			return x, r.Scan(&x.ID, &x.Initial, &x.Balance, &x.Debited, &x.Orders)
		})
		return err
	})
	if err != nil {
		return State{}, fmt.Errorf("load state: %w", err)
	}
	return s, nil
}

func collect[T any](ctx context.Context, tx pgx.Tx, sql string, scan pgx.RowToFunc[T]) ([]T, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	out, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}
	return out, nil
}
