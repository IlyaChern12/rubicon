//go:build integration

package sqltest

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Each benchmark operation is one whole transaction on one connection, as
// the gateway would send it: BEGIN, fence.enter, the statement, COMMIT.
// Run with:
//
//	go test -tags integration -run '^$' -bench . -benchtime 2000x ./test/sql/

func benchConn(b *testing.B, strategy contracts.LockStrategy) (*demo, *pgx.Conn) {
	b.Helper()
	d := newDemo(b, contracts.ModeProtect, strategy)
	c, err := d.app.Acquire(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(c.Release)
	return d, c.Conn()
}

func benchTx(b *testing.B, conn *pgx.Conn, enter bool, client, epochs, stmt string) {
	b.Helper()
	err := pgx.BeginFunc(b.Context(), conn, func(tx pgx.Tx) error {
		if enter {
			if _, err := tx.Exec(b.Context(), contracts.FenceEnterQuery, client, epochs, via); err != nil {
				return err
			}
		}
		_, err := tx.Exec(b.Context(), stmt)
		return err
	})
	if err != nil {
		b.Fatal(err)
	}
}

func BenchmarkEnter(b *testing.B) {
	for _, strategy := range []contracts.LockStrategy{contracts.LockStrategyRow, contracts.LockStrategyAdvisory} {
		b.Run(string(strategy)+"/baseline", func(b *testing.B) {
			_, conn := benchConn(b, strategy)
			for b.Loop() {
				benchTx(b, conn, false, "", "", "SELECT 1")
			}
		})
		b.Run(string(strategy)+"/same-epoch", func(b *testing.B) {
			_, conn := benchConn(b, strategy)
			epochs := fmt.Sprintf(`{%q:"1:1"}`, keyAccount1)
			for b.Loop() {
				benchTx(b, conn, true, "pod-a", epochs, "SELECT 1")
			}
		})
		b.Run(string(strategy)+"/new-epoch", func(b *testing.B) {
			_, conn := benchConn(b, strategy)
			n := 0
			for b.Loop() {
				n++
				benchTx(b, conn, true, "pod-a", fmt.Sprintf(`{%q:"1:%d"}`, keyAccount1, n), "SELECT 1")
			}
		})
	}
}

func BenchmarkProtectedWrite(b *testing.B) {
	for _, strategy := range []contracts.LockStrategy{contracts.LockStrategyRow, contracts.LockStrategyAdvisory} {
		b.Run(string(strategy)+"/unprotected", func(b *testing.B) {
			d, conn := benchConn(b, strategy)
			mustExec(b, d.db.Admin, `CREATE TABLE plain (id bigint PRIMARY KEY, balance bigint);
				INSERT INTO plain VALUES (1, 0); GRANT UPDATE, SELECT ON plain TO app_billing`)
			for b.Loop() {
				benchTx(b, conn, false, "", "", "UPDATE plain SET balance = balance + 1 WHERE id = 1")
			}
		})
		b.Run(string(strategy)+"/protected", func(b *testing.B) {
			_, conn := benchConn(b, strategy)
			epochs := fmt.Sprintf(`{%q:"1:1"}`, keyAccount1)
			for b.Loop() {
				benchTx(b, conn, true, "pod-a", epochs, "UPDATE accounts SET balance = balance + 1 WHERE id = 1")
			}
		})
	}
}

// BenchmarkServerSide runs b.N transactions inside one procedure call that
// commits after each of them, so the result is the cost of a transaction
// inside PostgreSQL without network round trips: the numbers to compare
// with NFR-03.
func BenchmarkServerSide(b *testing.B) {
	kinds := []string{"empty", "enter-same-epoch", "enter-new-epoch", "update-unprotected", "update-protected"}
	for _, strategy := range []contracts.LockStrategy{contracts.LockStrategyRow, contracts.LockStrategyAdvisory} {
		for _, kind := range kinds {
			b.Run(string(strategy)+"/"+kind, func(b *testing.B) {
				d, conn := benchConn(b, strategy)
				mustExec(b, d.db.Admin, benchProcedure)
				b.ResetTimer()
				if _, err := conn.Exec(b.Context(), "CALL bench_txn($1, $2)", kind, b.N); err != nil {
					b.Fatal(err)
				}
			})
		}
	}
}

const benchProcedure = `
CREATE TABLE plain (id bigint PRIMARY KEY, balance bigint);
INSERT INTO plain VALUES (1, 0);
GRANT UPDATE, SELECT ON plain TO app_billing;
CREATE PROCEDURE bench_txn(p_kind text, n int) LANGUAGE plpgsql AS $$
BEGIN
    FOR i IN 1..n LOOP
        CASE p_kind
        WHEN 'empty' THEN
            PERFORM 1;
        WHEN 'enter-same-epoch' THEN
            PERFORM fence.enter('pod-a', '{"lock:account:1":"1:1"}', 'gw');
        WHEN 'enter-new-epoch' THEN
            PERFORM fence.enter('pod-a', jsonb_build_object('lock:account:1', '1:' || i), 'gw');
        WHEN 'update-unprotected' THEN
            UPDATE plain SET balance = balance + 1 WHERE id = 1;
        WHEN 'update-protected' THEN
            PERFORM fence.enter('pod-a', '{"lock:account:1":"1:1"}', 'gw');
            UPDATE accounts SET balance = balance + 1 WHERE id = 1;
        END CASE;
        COMMIT;
    END LOOP;
END $$;
GRANT EXECUTE ON PROCEDURE bench_txn(text, int) TO app_billing;`
