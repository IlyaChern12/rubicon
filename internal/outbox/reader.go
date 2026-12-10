package outbox

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Filter selects journal events for reading.
type Filter struct {
	// Since is the earliest ts, inclusive.
	Since time.Time
	// Until is the latest ts, exclusive; zero means no limit.
	Until   time.Time
	Type    string
	LockKey string
	// After continues a previous read: only ids greater than it.
	After uuid.UUID
	Limit int
}

// Querier is satisfied by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// ReadEvents reads events from fence.outbox_event in id order, whether
// exported or not. It is what rubiconctl audit tail runs as
// rubicon_auditor.
func ReadEvents(ctx context.Context, q Querier, f Filter) ([]Record, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	until := f.Until
	if until.IsZero() {
		until = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	rows, err := q.Query(ctx, `
		SELECT id, ts, type, gateway_id, coalesce(client_id, ''), coalesce(lock_key, ''), coalesce(epoch, ''),
		       coalesce(table_name, ''), coalesce(mode, ''), coalesce(trace_id, ''), details
		  FROM fence.outbox_event
		 WHERE ts >= $1 AND ts < $2 AND id > $3
		   AND ($4 = '' OR type = $4) AND ($5 = '' OR lock_key = $5)
		 ORDER BY id
		 LIMIT $6`, f.Since, until, f.After, f.Type, f.LockKey, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: read events: %w", err)
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Row, error) {
		var x Row
		err := r.Scan(&x.ID, &x.TS, &x.Type, &x.GatewayID, &x.ClientID, &x.LockKey, &x.Epoch,
			&x.Table, &x.Mode, &x.TraceID, &x.Details)
		return x, err
	})
	if err != nil {
		return nil, fmt.Errorf("outbox: read events: %w", err)
	}
	out := make([]Record, 0, len(evs))
	for i := range evs {
		rec, err := RecordOf(&evs[i], "")
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// Bucket is what reading exported batches needs from the store.
type Bucket interface {
	List(ctx context.Context, prefix, startAfter string, limit int) ([]string, error)
	Get(ctx context.Context, key string) ([]byte, error)
}

// listPage is how many keys one List call asks for.
const listPage = 1000

// ExportRange writes, as JSON Lines, the exported events with ts in
// [from, to) that pass the filter. Batch keys start with the hour of their
// first event and a batch holds no event older than that, so only objects
// from the hour of from to the hour of to are read, plus lookback before
// from for batches that started earlier and reach into the range (a batch
// spans long only when events are rare). It returns the number of events
// written.
func ExportRange(ctx context.Context, b Bucket, prefix string, from, to time.Time, lookback time.Duration, f Filter, w io.Writer) (int, error) {
	if prefix == "" {
		prefix = DefaultPrefix
	}
	from, to = from.UTC(), to.UTC()
	start := prefix + from.Add(-max(lookback, 0)).Format("2006/01/02/15")
	last := prefix + to.Format("2006/01/02/15") + "/\xff"
	after := start
	written := 0
	for {
		keys, err := b.List(ctx, prefix, after, listPage)
		if err != nil {
			return written, fmt.Errorf("outbox: list %s: %w", prefix, err)
		}
		for _, k := range keys {
			if k > last {
				return written, nil
			}
			n, err := exportObject(ctx, b, k, from, to, f, w)
			written += n
			if err != nil {
				return written, err
			}
		}
		if len(keys) < listPage {
			return written, nil
		}
		after = keys[len(keys)-1]
	}
}

func exportObject(ctx context.Context, b Bucket, key string, from, to time.Time, f Filter, w io.Writer) (int, error) {
	if !strings.HasSuffix(key, ".jsonl.zst") {
		return 0, nil
	}
	obj, err := b.Get(ctx, key)
	if err != nil {
		return 0, fmt.Errorf("outbox: read %s: %w", key, err)
	}
	recs, err := DecodeBatch(obj)
	if err != nil {
		return 0, fmt.Errorf("outbox: %s: %w", key, err)
	}
	n := 0
	for i := range recs {
		r := &recs[i]
		ts, err := time.Parse(time.RFC3339Nano, r.TS)
		if err != nil || ts.Before(from) || !ts.Before(to) {
			continue
		}
		if (f.Type != "" && r.Type != f.Type) || (f.LockKey != "" && r.LockKey != f.LockKey) {
			continue
		}
		line, err := EncodeBatch(recs[i : i+1])
		if err != nil {
			return n, err
		}
		if _, err := w.Write(line); err != nil {
			return n, fmt.Errorf("outbox: write events: %w", err)
		}
		n++
	}
	return n, nil
}
