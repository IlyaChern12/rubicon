//go:build integration

package pgproxy

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// nfr01Cases are statement sequences run both directly and through the
// gateway. Each sequence starts on a fresh connection.
var nfr01Cases = [][]string{
	{"SELECT 1"},
	{"SELECT 1::int2, 2::int4, 3::int8, 1.5::float4, 2.25::float8, 12345678901234567890.123::numeric"},
	{"SELECT 'text', 'юникод ✓'::text, ''::text, NULL::text, 'a''b'"},
	{"SELECT '\\xdeadbeef'::bytea, true, false, NULL::bool"},
	{"SELECT '2026-12-08'::date, '2026-12-08 10:00:00+03'::timestamptz, '10:00'::time, '1 day 2 hours'::interval"},
	{"SELECT '{\"a\": [1, 2]}'::json, '{\"b\": null}'::jsonb, '{\"c\": 1}'::jsonb -> 'c'"},
	{"SELECT 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid, '192.168.0.1/24'::inet, '(1,2)'::point"},
	{"SELECT ARRAY[1, 2, 3], ARRAY['a', NULL], '{{1,2},{3,4}}'::int[]"},
	{"SELECT int4range(1, 10), '[2026-01-01,2026-02-01)'::daterange"},
	{"SELECT g, g * 2 FROM generate_series(1, 50) g"},
	{"SELECT id, balance FROM accounts ORDER BY id"},
	{"SELECT count(*), sum(balance), avg(balance) FROM accounts"},
	{"SELECT * FROM accounts WHERE id = -1"},
	{"SELECT 1 / 0"},
	{"SELECT no_such_column FROM accounts"},
	{"SELECT * FROM no_such_table"},
	{"SELEC 1"},
	{"SHOW server_version_num"},
	{"SHOW standard_conforming_strings"},
	{"SET application_name = 'nfr01'", "SHOW application_name"},
	{"SET LOCAL statement_timeout = '1s'"},
	{"BEGIN", "SELECT 1", "COMMIT"},
	{"BEGIN", "SELECT 1 / 0", "SELECT 1", "ROLLBACK", "SELECT 2"},
	{"BEGIN", "SAVEPOINT a", "SELECT 1 / 0", "ROLLBACK TO SAVEPOINT a", "SELECT 3", "COMMIT"},
	{"BEGIN", "SAVEPOINT a", "RELEASE SAVEPOINT a", "COMMIT"},
	{"BEGIN ISOLATION LEVEL REPEATABLE READ", "SELECT count(*) FROM accounts", "COMMIT"},
	{"BEGIN READ ONLY", "INSERT INTO audit_notes (body) VALUES ('ro')", "ROLLBACK"},
	{"START TRANSACTION", "SELECT 1", "END"},
	{"BEGIN", "DECLARE c CURSOR FOR SELECT g FROM generate_series(1, 10) g", "FETCH 3 FROM c", "FETCH 3 FROM c", "CLOSE c", "COMMIT"},
	{"BEGIN", "DECLARE h CURSOR WITH HOLD FOR SELECT 1", "COMMIT", "FETCH ALL FROM h", "CLOSE h"},
	{"COMMIT"},
	{"ROLLBACK"},
	{"CREATE TEMP TABLE t (id int, v text)", "INSERT INTO t VALUES (1, 'a'), (2, 'b')", "UPDATE t SET v = 'c' WHERE id = 2", "DELETE FROM t WHERE id = 1", "SELECT * FROM t"},
	{"CREATE TEMP TABLE m (id int PRIMARY KEY, v int)", "INSERT INTO m VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET v = m.v + 1 RETURNING *", "INSERT INTO m VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET v = m.v + 1 RETURNING *"},
	{"CREATE TEMP TABLE w (id int)", "WITH ins AS (INSERT INTO w VALUES (5) RETURNING id) SELECT id * 10 FROM ins"},
	{"CREATE TEMP TABLE tr (id int)", "INSERT INTO tr VALUES (1)", "TRUNCATE tr", "SELECT count(*) FROM tr"},
	{"INSERT INTO audit_notes (body) VALUES ('nfr01') RETURNING body"},
	{"PREPARE p(int) AS SELECT $1 + 1", "EXECUTE p(41)", "DEALLOCATE p"},
	{"DO $$BEGIN RAISE NOTICE 'hello'; END$$"},
	{"DO $$BEGIN RAISE EXCEPTION 'custom' USING ERRCODE = 'P0001'; END$$"},
	{"NOTIFY nfr01_channel, 'payload'"},
	{"LISTEN nfr01_channel", "UNLISTEN nfr01_channel"},
	{"EXPLAIN SELECT * FROM accounts WHERE id = 1"},
	{"SELECT pg_typeof(now()), current_user, session_user"},
	{"SELECT repeat('x', 100000)"},
	{"SELECT * FROM (VALUES (1, 'one'), (2, 'two')) v(n, name) ORDER BY n DESC"},
	{"SELECT lock_timeout FROM (SELECT current_setting('lock_timeout') AS lock_timeout) s"},
	{"LOCK TABLE audit_notes IN ACCESS SHARE MODE"},
	{"BEGIN", "LOCK TABLE audit_notes IN ACCESS SHARE MODE", "COMMIT"},
	{"VALUES (1)"},
}

// transcript runs a case and renders every result as text.
func transcript(ctx context.Context, c *pgx.Conn, stmts []string) string {
	var b strings.Builder
	for _, sql := range stmts {
		rows, err := c.Query(ctx, sql)
		if err != nil {
			fmt.Fprintf(&b, "%s => error %s\n", sql, pgCode(err))
			continue
		}
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				fmt.Fprintf(&b, "  values error %v\n", err)
				break
			}
			fmt.Fprintf(&b, "  %v\n", vals)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			fmt.Fprintf(&b, "%s => error %s\n", sql, pgCode(err))
			continue
		}
		fmt.Fprintf(&b, "%s => %s\n", sql, rows.CommandTag())
	}
	fmt.Fprintf(&b, "status %c\n", c.PgConn().TxStatus())
	return b.String()
}

func TestNFR01_ResultsMatchDirectConnection(t *testing.T) {
	pg := startPostgres(t)
	px := startProxy(t, pg.addr, "pod-a")
	if len(nfr01Cases) < 50 {
		t.Fatalf("only %d cases", len(nfr01Cases))
	}
	for _, m := range execModes[:2] {
		t.Run(m.name, func(t *testing.T) {
			ctx := ctxT(t)
			for i, stmts := range nfr01Cases {
				direct := connect(t, pg.direct, m.mode)
				proxied := connect(t, px.dsn, m.mode)
				want := transcript(ctx, direct, stmts)
				got := transcript(ctx, proxied, stmts)
				if got != want {
					t.Errorf("case %d differs\ndirect:\n%s\ngateway:\n%s", i, want, got)
				}
				_ = direct.Close(ctx)
				_ = proxied.Close(ctx)
			}
		})
	}
}
