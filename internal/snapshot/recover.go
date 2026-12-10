package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

// Reasons a window counts as partial.
const (
	PartialRejected  = "write_rejected"
	PartialPrecommit = "precommit_rollback"
	// PartialNotReleased: writes were accepted but the lock was never
	// released under this epoch, so the lease ran out while the owner was
	// still at work.
	PartialNotReleased = "not_released"
)

// maxCurrentRows bounds the rows shown per table.
const maxCurrentRows = 100

// Querier is satisfied by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Write is an accepted write or a refusal seen in the journal.
type Write struct {
	TS     time.Time `json:"ts"`
	Type   string    `json:"type"`
	Table  string    `json:"table,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// TableState is what recover knows about one table of a window: the row
// before the first write of the owner and the rows that now carry the key.
type TableState struct {
	Table      string            `json:"table"`
	Operation  string            `json:"operation"`
	Before     json.RawMessage   `json:"before"`
	Current    []json.RawMessage `json:"current"`
	PrimaryKey []string          `json:"primary_key"`
}

// Window is one ownership window of a lock key: everything the journal
// holds for one epoch.
type Window struct {
	LockKey  string    `json:"lock_key"`
	Epoch    string    `json:"epoch"`
	ClientID string    `json:"client_id,omitempty"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	Accepted []Write   `json:"accepted,omitempty"`
	Refused  []Write   `json:"refused,omitempty"`
	Released bool      `json:"released"`
	// Partial lists why the window looks interrupted; empty means complete.
	Partial []string `json:"partial,omitempty"`
	// SupersededBy is a later epoch that wrote under the same key. Undoing
	// this window would then also undo that owner's work.
	SupersededBy string       `json:"superseded_by,omitempty"`
	Tables       []TableState `json:"tables,omitempty"`
}

// FindWindows reads the journal of lockKey in [from, to) from
// fence.outbox_event and returns its windows in epoch order. Partial
// windows get their before-images and the current rows of their tables.
func FindWindows(ctx context.Context, q Querier, lockKey string, from, to time.Time) ([]Window, error) {
	rows, err := q.Query(ctx, `
		SELECT ts, type, coalesce(epoch, ''), coalesce(client_id, ''), coalesce(table_name, ''),
		       coalesce(details->>'reason', '')
		  FROM fence.outbox_event
		 WHERE lock_key = $1 AND ts >= $2 AND ts < $3
		 ORDER BY ts, id`, lockKey, from, to)
	if err != nil {
		return nil, fmt.Errorf("snapshot: read journal of %s: %w", lockKey, err)
	}
	byEpoch := map[string]*Window{}
	var order []contracts.Epoch
	for rows.Next() {
		var (
			w             Write
			epoch, client string
		)
		if err := rows.Scan(&w.TS, &w.Type, &epoch, &client, &w.Table, &w.Reason); err != nil {
			rows.Close()
			return nil, fmt.Errorf("snapshot: scan journal: %w", err)
		}
		e, err := contracts.ParseEpoch(epoch)
		if err != nil || e.IsZero() {
			continue
		}
		win := byEpoch[epoch]
		if win == nil {
			win = &Window{LockKey: lockKey, Epoch: epoch, Start: w.TS}
			byEpoch[epoch] = win
			order = append(order, e)
		}
		win.End = w.TS
		if win.ClientID == "" && client != "" {
			win.ClientID = client
		}
		switch contracts.EventType(w.Type) {
		case contracts.EventWriteAccepted:
			win.Accepted = append(win.Accepted, w)
		case contracts.EventWriteRejected, contracts.EventPrecommitRollback:
			win.Refused = append(win.Refused, w)
		case contracts.EventLockReleased:
			win.Released = true
		default:
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("snapshot: read journal of %s: %w", lockKey, err)
	}
	slices.SortFunc(order, contracts.Epoch.Compare)

	out := make([]Window, 0, len(order))
	for i, e := range order {
		win := byEpoch[e.String()]
		win.Partial = partialReasons(win)
		for _, later := range order[i+1:] {
			if len(byEpoch[later.String()].Accepted) > 0 {
				win.SupersededBy = later.String()
				break
			}
		}
		if len(win.Partial) > 0 && len(win.Accepted) > 0 {
			if win.Tables, err = tableStates(ctx, q, lockKey, win.Epoch); err != nil {
				return nil, err
			}
		}
		out = append(out, *win)
	}
	return out, nil
}

func partialReasons(w *Window) []string {
	var r []string
	for _, x := range w.Refused {
		reason := PartialRejected
		if x.Type == string(contracts.EventPrecommitRollback) {
			reason = PartialPrecommit
		}
		if !slices.Contains(r, reason) {
			r = append(r, reason)
		}
	}
	if len(w.Accepted) > 0 && !w.Released {
		r = append(r, PartialNotReleased)
	}
	return r
}

func tableStates(ctx context.Context, q Querier, lockKey, epoch string) ([]TableState, error) {
	rows, err := q.Query(ctx, `
		SELECT table_name, operation, row_data FROM fence.before_image
		 WHERE lock_key = $1 AND epoch = $2 ORDER BY ts, id`, lockKey, epoch)
	if err != nil {
		return nil, fmt.Errorf("snapshot: read before-images: %w", err)
	}
	states, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TableState, error) {
		var (
			s   TableState
			row []byte
		)
		err := r.Scan(&s.Table, &s.Operation, &row)
		if len(row) > 0 && string(row) != "null" {
			s.Before = compact(row)
		}
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot: read before-images: %w", err)
	}
	for i := range states {
		s := &states[i]
		if s.PrimaryKey, err = primaryKey(ctx, q, s.Table); err != nil {
			return nil, err
		}
		if s.Current, err = currentRows(ctx, q, s.Table, lockKey); err != nil {
			return nil, err
		}
	}
	return states, nil
}

func primaryKey(ctx context.Context, q Querier, table string) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT a.attname FROM pg_index i
		  JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
		 WHERE i.indrelid = $1::regclass AND i.indisprimary
		 ORDER BY array_position(i.indkey::int2[], a.attnum)`, table)
	if err != nil {
		return nil, fmt.Errorf("snapshot: primary key of %s: %w", table, err)
	}
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("snapshot: primary key of %s: %w", table, err)
	}
	return cols, nil
}

// currentRows finds the rows whose key expression, taken from the active
// mapping of the table, gives lockKey. The expression is parsed again with
// the restricted grammar of fenceschema before it goes into SQL.
func currentRows(ctx context.Context, q Querier, table, lockKey string) ([]json.RawMessage, error) {
	rows, err := q.Query(ctx, `
		SELECT lm.key_expr FROM fence.lock_mapping lm
		  JOIN fence.config_version cv ON cv.version = lm.config_version
		 WHERE cv.status = 'active' AND lm.table_name = $1`, table)
	if err != nil {
		return nil, fmt.Errorf("snapshot: mapping of %s: %w", table, err)
	}
	exprs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("snapshot: mapping of %s: %w", table, err)
	}
	if len(exprs) == 0 {
		return nil, nil
	}
	tn, err := fenceschema.ParseTableName(table)
	if err != nil {
		return nil, err
	}
	ke, err := fenceschema.ParseKeyExpr(exprs[0])
	if err != nil {
		return nil, fmt.Errorf("snapshot: key expression of %s: %w", table, err)
	}
	sql := fmt.Sprintf(`SELECT to_jsonb(t)::text FROM %s t WHERE (%s) = $1 ORDER BY 1 LIMIT %d`,
		tn.Quoted(), ke.Render("t"), maxCurrentRows)
	rows, err = q.Query(ctx, sql, lockKey)
	if err != nil {
		return nil, fmt.Errorf("snapshot: current rows of %s: %w", table, err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("snapshot: current rows of %s: %w", table, err)
	}
	out := make([]json.RawMessage, len(texts))
	for i, s := range texts {
		out[i] = compact([]byte(s))
	}
	return out, nil
}

func compact(b []byte) json.RawMessage {
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		return slices.Clone(b)
	}
	return buf.Bytes()
}

// RenderSQL writes a compensation script for the partial windows. Nothing
// in it runs on its own: it ends with ROLLBACK, and statements for a window
// that a later owner wrote over are commented out.
func RenderSQL(w io.Writer, lockKey string, windows []Window) error {
	var b strings.Builder
	b.WriteString("-- Compensation for lock key " + oneLine(lockKey) + ".\n")
	b.WriteString("-- Built by rubiconctl recover from the audit journal. Review every statement:\n")
	b.WriteString("-- it restores the row as it was before the first write of the owner and\n")
	b.WriteString("-- overwrites whatever happened to it since. Replace ROLLBACK with COMMIT to apply.\n\n")
	b.WriteString("SET standard_conforming_strings = on;\nBEGIN;\n")
	found := false
	for i := range windows {
		win := &windows[i]
		if len(win.Partial) == 0 || len(win.Accepted) == 0 {
			continue
		}
		found = true
		renderWindow(&b, win)
	}
	if !found {
		b.WriteString("\n-- No partial ownership window with accepted writes: nothing to compensate.\n")
	}
	b.WriteString("\nROLLBACK;\n")
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("snapshot: write script: %w", err)
	}
	return nil
}

func renderWindow(b *strings.Builder, win *Window) {
	fmt.Fprintf(b, "\n-- Epoch %s, client %s: %s.\n", win.Epoch, oneLine(win.ClientID), strings.Join(win.Partial, ", "))
	prefix := ""
	if win.SupersededBy != "" {
		fmt.Fprintf(b, "-- Epoch %s wrote under this key later; undoing this window would undo its writes too.\n", win.SupersededBy)
		b.WriteString("-- The statements are commented out.\n")
		prefix = "-- "
	}
	if len(win.Tables) == 0 {
		b.WriteString("-- No before-image is stored for this window.\n")
	}
	for i := range win.Tables {
		renderTable(b, &win.Tables[i], prefix)
	}
}

func renderTable(b *strings.Builder, s *TableState, prefix string) {
	tn, err := fenceschema.ParseTableName(s.Table)
	if err != nil {
		fmt.Fprintf(b, "-- %s: table name not supported, restore by hand.\n", oneLine(s.Table))
		return
	}
	table := tn.Quoted()
	switch {
	case len(s.Before) == 0:
		fmt.Fprintf(b, "-- %s: the first write was an INSERT, there is no earlier row. Rows that carry the key now:\n", tn)
		for _, row := range s.Current {
			if cond, ok := pkCondition(s.PrimaryKey, row); ok {
				fmt.Fprintf(b, "-- DELETE FROM %s WHERE %s;\n", table, cond)
			} else {
				fmt.Fprintf(b, "--   %s\n", oneLine(string(row)))
			}
		}
	case len(s.PrimaryKey) == 0:
		fmt.Fprintf(b, "-- %s has no primary key, restore by hand. Row before the first write:\n--   %s\n", tn, oneLine(string(s.Before)))
	case strings.EqualFold(s.Operation, "DELETE"):
		fmt.Fprintf(b, "-- %s: the first write deleted the row; put it back.\n", tn)
		line(b, prefix, fmt.Sprintf("INSERT INTO %s SELECT * FROM jsonb_populate_record(NULL::%s, %s::jsonb) ON CONFLICT DO NOTHING;",
			table, table, literal(string(s.Before))))
	default:
		fmt.Fprintf(b, "-- %s: the first write was an %s; restore the row.\n", tn, strings.ToUpper(s.Operation))
		var cols map[string]json.RawMessage
		if err := json.Unmarshal(s.Before, &cols); err != nil {
			fmt.Fprintf(b, "-- before-image is not a JSON object, restore by hand: %s\n", oneLine(string(s.Before)))
			return
		}
		var set []string
		for c := range cols {
			if !slices.Contains(s.PrimaryKey, c) {
				set = append(set, quoteIdent(c)+" = r."+quoteIdent(c))
			}
		}
		slices.Sort(set)
		var where []string
		for _, c := range s.PrimaryKey {
			where = append(where, "t."+quoteIdent(c)+" = r."+quoteIdent(c))
		}
		if len(set) == 0 {
			fmt.Fprintf(b, "-- %s has only key columns, nothing to restore.\n", tn)
			return
		}
		line(b, prefix, fmt.Sprintf("UPDATE %s AS t SET %s", table, strings.Join(set, ", ")))
		line(b, prefix, fmt.Sprintf("  FROM jsonb_populate_record(NULL::%s, %s::jsonb) AS r", table, literal(string(s.Before))))
		line(b, prefix, fmt.Sprintf(" WHERE %s;", strings.Join(where, " AND ")))
	}
}

func line(b *strings.Builder, prefix, s string) {
	b.WriteString(prefix)
	b.WriteString(s)
	b.WriteByte('\n')
}

// pkCondition builds "pk = value" from a row, values as JSON text cast by
// PostgreSQL from the column type.
func pkCondition(pk []string, row json.RawMessage) (string, bool) {
	if len(pk) == 0 {
		return "", false
	}
	var cols map[string]json.RawMessage
	if err := json.Unmarshal(row, &cols); err != nil {
		return "", false
	}
	conds := make([]string, 0, len(pk))
	for _, c := range pk {
		v, ok := cols[c]
		if !ok {
			return "", false
		}
		val := string(v)
		var s string
		if json.Unmarshal(v, &s) == nil {
			val = s
		}
		conds = append(conds, quoteIdent(c)+" = "+literal(val))
	}
	return strings.Join(conds, " AND "), true
}

func literal(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// oneLine keeps journal values from breaking out of an SQL comment.
func oneLine(s string) string {
	return strings.NewReplacer("\n", " ", "\r", " ").Replace(s)
}
