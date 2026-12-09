// Package inventory is the stock reservation logic shared by the redsync
// service and the manual fencing reference: the PostgreSQL store, the pause
// between read and write, and the HTTP surface. The two services differ only
// in how they lock and in whether the write carries a fencing token.
package inventory

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Errors returned by the store.
var (
	ErrUnknownSKU = errors.New("unknown sku")
	// ErrWriteRejected means the database refused the write with
	// serialization_failure; through the gateway this is a fenced stale write.
	ErrWriteRejected = errors.New("write rejected by database")
	// ErrStaleToken means the fencing token of the write is not newer than
	// the one already stored in the row.
	ErrStaleToken = errors.New("stale fencing token")
)

// Store reads and writes stock in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore wraps an open pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	return nil
}

// ReadQty reads the current quantity in its own short transaction. The read
// is deliberately outside the write transaction: the lock, not the database,
// is what the service relies on to keep the value current.
func (s *Store) ReadQty(ctx context.Context, sku string) (int64, error) {
	var qty int64
	err := s.pool.QueryRow(ctx, `SELECT qty FROM inventory WHERE sku = $1`, sku).Scan(&qty)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrUnknownSKU
	}
	if err != nil {
		return 0, fmt.Errorf("read qty of %s: %w", sku, err)
	}
	return qty, nil
}

// Reserve writes before-1 and records the reservation in one transaction.
func (s *Store) Reserve(ctx context.Context, sku string, before int64, instance string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE inventory SET qty = $1 WHERE sku = $2`, before-1, sku); err != nil {
			return fmt.Errorf("update inventory: %w", err)
		}
		return insertReservation(ctx, tx, sku, before, instance, nil)
	})
	return classify(err)
}

// ReserveFenced is Reserve guarded by a fencing token: the row keeps the
// highest token that has written it, and a write with an older token
// changes nothing.
func (s *Store) ReserveFenced(ctx context.Context, sku string, before, token int64, instance string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE inventory SET qty = $1, version = $3 WHERE sku = $2 AND version < $3`,
			before-1, sku, token)
		if err != nil {
			return fmt.Errorf("update inventory: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrStaleToken
		}
		return insertReservation(ctx, tx, sku, before, instance, &token)
	})
	return classify(err)
}

func insertReservation(ctx context.Context, tx pgx.Tx, sku string, before int64, instance string, token *int64) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO reservations (sku, qty_before, qty_after, instance, fence_token) VALUES ($1, $2, $3, $4, $5)`,
		sku, before, before-1, instance, token)
	if err != nil {
		return fmt.Errorf("insert reservation: %w", err)
	}
	return nil
}

// classify maps serialization_failure to ErrWriteRejected and keeps the
// server message, which carries the reason when the gateway rejected it.
func classify(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40001" {
		return fmt.Errorf("%w: %s", ErrWriteRejected, pgErr.Message)
	}
	return err
}
