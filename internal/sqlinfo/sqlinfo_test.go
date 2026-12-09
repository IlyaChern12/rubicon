package sqlinfo

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestParseKinds(t *testing.T) {
	tests := []struct {
		sql        string
		kind       Kind
		tables     []string
		opaque     bool
		chain      bool
		noTxnBlock bool
		needsBlock bool
	}{
		{sql: "SELECT 1", kind: KindRead},
		{sql: "select * from accounts where id = $1 for update", kind: KindRead},
		{sql: "VALUES (1), (2)", kind: KindRead},
		{sql: "SHOW search_path", kind: KindRead},
		{sql: "EXPLAIN UPDATE accounts SET balance = 0", kind: KindRead},
		{sql: "EXPLAIN (ANALYZE) UPDATE accounts SET balance = 0", kind: KindWrite, tables: []string{"accounts"}},
		{sql: "EXPLAIN (ANALYZE false) DELETE FROM accounts", kind: KindRead},
		{sql: "INSERT INTO public.accounts(id) VALUES (1)", kind: KindWrite, tables: []string{"public.accounts"}},
		{sql: "UPDATE billing.accounts a SET balance = balance - 1 WHERE a.id = 1", kind: KindWrite, tables: []string{"billing.accounts"}},
		{sql: "DELETE FROM accounts USING orders WHERE orders.id = accounts.id", kind: KindWrite, tables: []string{"accounts"}},
		{
			sql:  "MERGE INTO stock s USING incoming i ON s.id = i.id WHEN MATCHED THEN UPDATE SET qty = i.qty",
			kind: KindWrite, tables: []string{"stock"},
		},
		{
			sql:  "WITH moved AS (DELETE FROM queue RETURNING *) INSERT INTO archive SELECT * FROM moved",
			kind: KindWrite, tables: []string{"archive", "queue"},
		},
		{
			sql:  "WITH upd AS (UPDATE accounts SET balance = 0 RETURNING id) SELECT * FROM upd",
			kind: KindWrite, tables: []string{"accounts"},
		},
		{sql: "WITH x AS (SELECT 1) SELECT * FROM x", kind: KindRead},
		{sql: "COPY accounts FROM STDIN", kind: KindWrite, tables: []string{"accounts"}},
		{sql: "COPY accounts TO STDOUT", kind: KindRead},
		{sql: "COPY (SELECT 1) TO STDOUT", kind: KindRead},
		{sql: "TRUNCATE accounts, public.orders", kind: KindWrite, tables: []string{"accounts", "public.orders"}},
		{sql: "SELECT * INTO copy_of FROM accounts", kind: KindDDL},
		{sql: "CREATE TABLE t (id int)", kind: KindDDL},
		{sql: "CREATE INDEX CONCURRENTLY i ON t (id)", kind: KindDDL, noTxnBlock: true},
		{sql: "CREATE INDEX i ON t (id)", kind: KindDDL},
		{sql: "DROP INDEX CONCURRENTLY i", kind: KindDDL, noTxnBlock: true},
		{sql: "REINDEX (CONCURRENTLY) TABLE t", kind: KindDDL, noTxnBlock: true},
		{sql: "VACUUM accounts", kind: KindUtility, noTxnBlock: true},
		{sql: "CREATE DATABASE x", kind: KindUtility, noTxnBlock: true},
		{sql: "ALTER SYSTEM SET work_mem = '1MB'", kind: KindUtility, noTxnBlock: true},
		{sql: "BEGIN", kind: KindBegin},
		{sql: "BEGIN ISOLATION LEVEL SERIALIZABLE", kind: KindBegin},
		{sql: "START TRANSACTION READ ONLY", kind: KindBegin},
		{sql: "COMMIT", kind: KindCommit},
		{sql: "END", kind: KindCommit},
		{sql: "COMMIT AND CHAIN", kind: KindCommit, chain: true},
		{sql: "PREPARE TRANSACTION 'x'", kind: KindCommit},
		{sql: "ROLLBACK", kind: KindRollback},
		{sql: "ABORT", kind: KindRollback},
		{sql: "ROLLBACK AND CHAIN", kind: KindRollback, chain: true},
		{sql: "SAVEPOINT a", kind: KindSavepoint},
		{sql: "RELEASE SAVEPOINT a", kind: KindSavepoint},
		{sql: "ROLLBACK TO SAVEPOINT a", kind: KindSavepoint},
		{sql: "COMMIT PREPARED 'x'", kind: KindUtility, noTxnBlock: true},
		{sql: "SET application_name = 'x'", kind: KindUtility},
		{sql: "LISTEN ch", kind: KindUtility},
		{sql: "NOTIFY ch, 'x'", kind: KindUtility},
		{sql: "DECLARE c CURSOR FOR SELECT 1", kind: KindUtility, needsBlock: true},
		{sql: "DECLARE c CURSOR WITH HOLD FOR SELECT 1", kind: KindUtility},
		{sql: "FETCH 10 FROM c", kind: KindUtility},
		{sql: "PREPARE p AS SELECT 1", kind: KindUtility},
		{sql: "LOCK TABLE accounts IN EXCLUSIVE MODE", kind: KindUtility, needsBlock: true},
		{sql: "EXECUTE p", kind: KindWrite, opaque: true},
		{sql: "CALL do_things()", kind: KindWrite, opaque: true},
		{sql: "DO $$BEGIN NULL; END$$", kind: KindWrite, opaque: true},
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			s, err := Parse(tt.sql)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if len(s.Statements) != 1 {
				t.Fatalf("got %d statements, want 1", len(s.Statements))
			}
			st := s.Statements[0]
			got := slices.Clone(st.Tables)
			slices.Sort(got)
			if st.Kind != tt.kind || !slices.Equal(got, tt.tables) || st.Opaque != tt.opaque ||
				st.Chain != tt.chain || st.NoTxnBlock != tt.noTxnBlock || st.NeedsBlock != tt.needsBlock {
				t.Errorf("got %+v, want kind=%v tables=%v opaque=%v chain=%v noTxnBlock=%v",
					st, tt.kind, tt.tables, tt.opaque, tt.chain, tt.noTxnBlock)
			}
		})
	}
}

func TestParseOffsets(t *testing.T) {
	sql := "BEGIN; -- start\nUPDATE accounts SET balance = 1 WHERE id = 'a;b';  COMMIT"
	s, err := Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	wantKinds := []Kind{KindBegin, KindWrite, KindCommit}
	if len(s.Statements) != len(wantKinds) {
		t.Fatalf("got %d statements", len(s.Statements))
	}
	for i, st := range s.Statements {
		if st.Kind != wantKinds[i] {
			t.Errorf("statement %d: kind %v, want %v", i, st.Kind, wantKinds[i])
		}
	}
	if got := sql[s.Statements[1].Offset : s.Statements[1].Offset+s.Statements[1].Length]; got != " -- start\nUPDATE accounts SET balance = 1 WHERE id = 'a;b'" {
		t.Errorf("statement 1 text %q", got)
	}
	last := s.Statements[2]
	if got := sql[last.Offset : last.Offset+last.Length]; got != "  COMMIT" {
		t.Errorf("last statement text %q", got)
	}
	if !s.HasWrite() {
		t.Error("HasWrite = false")
	}
}

func TestParseEmptyAndErrors(t *testing.T) {
	s, err := Parse("  ;; -- nothing\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Statements) != 0 {
		t.Errorf("got %d statements for empty script", len(s.Statements))
	}
	if _, err := Parse("SELEC 1"); !errors.Is(err, ErrParse) {
		t.Errorf("err = %v, want ErrParse", err)
	}
}

func TestKindString(t *testing.T) {
	if KindCommit.String() != "commit" || Kind(200).String() != "kind(200)" {
		t.Error("unexpected Kind.String")
	}
	for _, k := range []Kind{KindBegin, KindCommit, KindRollback, KindSavepoint} {
		if !k.IsTxnControl() {
			t.Errorf("%v.IsTxnControl() = false", k)
		}
	}
	if KindWrite.IsTxnControl() {
		t.Error("write is not transaction control")
	}
}

func TestAnalyzerCache(t *testing.T) {
	a := NewAnalyzer(2, 64)
	for range 3 {
		if _, err := a.Analyze("SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	hits, misses, n := a.Stats()
	if hits != 2 || misses != 1 || n != 1 {
		t.Errorf("hits=%d misses=%d entries=%d", hits, misses, n)
	}

	_, _ = a.Analyze("SELECT 2")
	_, _ = a.Analyze("SELECT 3")
	if _, _, n := a.Stats(); n != 2 {
		t.Errorf("entries = %d, want 2 after eviction", n)
	}

	if _, err := a.Analyze("SELEC"); !errors.Is(err, ErrParse) {
		t.Errorf("err = %v", err)
	}
	if _, err := a.Analyze("SELEC"); !errors.Is(err, ErrParse) {
		t.Errorf("cached err = %v", err)
	}

	long := "SELECT '" + string(make([]byte, 0, 80)) + "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'"
	before, _, _ := a.Stats()
	if _, err := a.Analyze(long); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Analyze(long); err != nil {
		t.Fatal(err)
	}
	if after, _, _ := a.Stats(); after != before {
		t.Error("long text must bypass the cache")
	}
}

func TestAnalyzerConcurrent(t *testing.T) {
	a := NewAnalyzer(0, 0)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				sql := fmt.Sprintf("UPDATE t%d SET x = %d", i%17, g)
				s, err := a.Analyze(sql)
				if err != nil || s.Statements[0].Kind != KindWrite {
					t.Errorf("Analyze(%q) = %+v, %v", sql, s, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"SELECT 1", "BEGIN; UPDATE a SET b=1; COMMIT", "COPY t FROM STDIN", "'", "$$"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		s, err := Parse(sql)
		if err != nil {
			return
		}
		for _, st := range s.Statements {
			if st.Offset < 0 || st.Length < 0 || st.Offset+st.Length > len(sql) {
				t.Fatalf("statement range %d+%d out of %d", st.Offset, st.Length, len(sql))
			}
		}
	})
}
