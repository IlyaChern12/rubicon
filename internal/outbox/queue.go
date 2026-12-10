package outbox

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Row is one fence.outbox_event row.
type Row struct {
	ID        uuid.UUID
	TS        time.Time
	Type      string
	GatewayID string
	ClientID  string
	LockKey   string
	Epoch     string
	Table     string
	Mode      string
	TraceID   string
	Details   []byte
}

// Queue is the outbox table as the exporter sees it.
type Queue interface {
	// Claim names up to n unclaimed rows as one batch and commits that.
	// name gets the first and last id in id order and returns the batch
	// name. It returns the name and the number of rows, 0 when there are
	// none.
	Claim(ctx context.Context, n int, name func(first, last uuid.UUID) string) (string, int, error)
	// Finish holds the batch, passes its rows in id order to upload and,
	// if upload succeeds, marks them exported. It returns the number of
	// rows marked; 0 without error when another exporter holds the batch
	// or it is already exported.
	Finish(ctx context.Context, batch string, upload func(ctx context.Context, rows []Row) error) (int, error)
	// Abandoned returns up to limit batches that are claimed but not
	// exported.
	Abandoned(ctx context.Context, limit int) ([]string, error)
	// Lag returns the age of the oldest row not yet exported.
	Lag(ctx context.Context) (time.Duration, error)
}

// DB is satisfied by *pgxpool.Pool.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// PGQueue is fence.outbox_event, used as rubicon_exporter.
type PGQueue struct {
	db DB
}

// NewPGQueue returns the queue on db.
func NewPGQueue(db DB) *PGQueue { return &PGQueue{db: db} }

// Claim implements Queue.
func (q *PGQueue) Claim(ctx context.Context, n int, name func(first, last uuid.UUID) string) (batch string, count int, err error) {
	err = pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id FROM fence.outbox_event
			 WHERE exported_at IS NULL AND batch IS NULL
			 ORDER BY id
			 LIMIT $1
			   FOR UPDATE SKIP LOCKED`, n)
		if err != nil {
			return fmt.Errorf("select unclaimed events: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return fmt.Errorf("select unclaimed events: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		batch = name(ids[0], ids[len(ids)-1])
		if _, err := tx.Exec(ctx, `UPDATE fence.outbox_event SET batch = $1 WHERE id = ANY($2)`, batch, ids); err != nil {
			return fmt.Errorf("claim batch: %w", err)
		}
		count = len(ids)
		return nil
	})
	if err != nil {
		return "", 0, fmt.Errorf("outbox: %w", err)
	}
	return batch, count, nil
}

// Finish implements Queue. The batch is held by a transaction-level
// advisory lock on its name, so two replicas finishing the same abandoned
// batch do not upload it twice at the same time; uploading it twice in a row
// would also be harmless.
func (q *PGQueue) Finish(ctx context.Context, batch string, upload func(ctx context.Context, rows []Row) error) (int, error) {
	tx, err := q.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("outbox: begin: %w", err)
	}
	defer func() {
		// Rollback after a successful commit is a no-op.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	var mine bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, batch).Scan(&mine); err != nil {
		return 0, fmt.Errorf("outbox: lock batch %s: %w", batch, err)
	}
	if !mine {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, ts, type, gateway_id, coalesce(client_id, ''), coalesce(lock_key, ''), coalesce(epoch, ''),
		       coalesce(table_name, ''), coalesce(mode, ''), coalesce(trace_id, ''), details
		  FROM fence.outbox_event
		 WHERE batch = $1 AND exported_at IS NULL
		 ORDER BY id`, batch)
	if err != nil {
		return 0, fmt.Errorf("outbox: read batch %s: %w", batch, err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Row, error) {
		var x Row
		err := r.Scan(&x.ID, &x.TS, &x.Type, &x.GatewayID, &x.ClientID, &x.LockKey, &x.Epoch,
			&x.Table, &x.Mode, &x.TraceID, &x.Details)
		return x, err
	})
	if err != nil {
		return 0, fmt.Errorf("outbox: read batch %s: %w", batch, err)
	}
	if len(out) == 0 {
		return 0, nil
	}
	if err := upload(ctx, out); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE fence.outbox_event SET exported_at = clock_timestamp()
		 WHERE batch = $1 AND exported_at IS NULL`, batch)
	if err != nil {
		return 0, fmt.Errorf("outbox: mark %s exported: %w", batch, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("outbox: commit %s: %w", batch, err)
	}
	return int(tag.RowsAffected()), nil
}

// Abandoned implements Queue.
func (q *PGQueue) Abandoned(ctx context.Context, limit int) ([]string, error) {
	rows, err := q.db.Query(ctx, `
		SELECT DISTINCT batch FROM fence.outbox_event
		 WHERE exported_at IS NULL AND batch IS NOT NULL
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: find abandoned batches: %w", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("outbox: find abandoned batches: %w", err)
	}
	return keys, nil
}

// Lag implements Queue.
func (q *PGQueue) Lag(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := q.db.QueryRow(ctx, `
		SELECT coalesce(extract(epoch FROM clock_timestamp() - min(ts)), 0)::float8
		  FROM fence.outbox_event WHERE exported_at IS NULL`).Scan(&seconds)
	if err != nil {
		return 0, fmt.Errorf("outbox: read lag: %w", err)
	}
	return time.Duration(max(seconds, 0) * float64(time.Second)), nil
}
