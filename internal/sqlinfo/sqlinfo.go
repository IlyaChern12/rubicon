package sqlinfo

import (
	"errors"
	"fmt"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

// Kind is the class of one SQL statement.
type Kind uint8

// Statement kinds.
const (
	KindUnknown Kind = iota
	// KindRead does not change table data: SELECT, VALUES, SHOW, EXPLAIN
	// without ANALYZE, COPY ... TO.
	KindRead
	// KindWrite changes table data: INSERT, UPDATE, DELETE, MERGE,
	// COPY ... FROM, TRUNCATE, writable CTEs, and statements whose body is
	// not visible in the text (EXECUTE, CALL, DO).
	KindWrite
	// KindDDL changes the schema.
	KindDDL
	// KindBegin starts a transaction block: BEGIN, START TRANSACTION.
	KindBegin
	// KindCommit ends a transaction block with a commit: COMMIT, END,
	// PREPARE TRANSACTION.
	KindCommit
	// KindRollback ends a transaction block with a rollback.
	KindRollback
	// KindSavepoint is SAVEPOINT, RELEASE or ROLLBACK TO SAVEPOINT.
	KindSavepoint
	// KindUtility is session-level work without table writes: SET, LISTEN,
	// NOTIFY, DECLARE, FETCH, PREPARE, DEALLOCATE, DISCARD, LOCK and others.
	KindUtility
)

var kindNames = [...]string{
	KindUnknown:   "unknown",
	KindRead:      "read",
	KindWrite:     "write",
	KindDDL:       "ddl",
	KindBegin:     "begin",
	KindCommit:    "commit",
	KindRollback:  "rollback",
	KindSavepoint: "savepoint",
	KindUtility:   "utility",
}

// String returns the lower-case name of the kind.
func (k Kind) String() string {
	if int(k) < len(kindNames) {
		return kindNames[k]
	}
	return fmt.Sprintf("kind(%d)", k)
}

// IsTxnControl reports whether the statement starts or ends a transaction
// block or works with savepoints.
func (k Kind) IsTxnControl() bool {
	switch k {
	case KindBegin, KindCommit, KindRollback, KindSavepoint:
		return true
	default:
		return false
	}
}

// Statement describes one statement of a script.
type Statement struct {
	Kind Kind
	// Tables are the relations the statement writes, as written in the
	// text: "schema.table" when the schema is given, otherwise "table".
	Tables []string
	// Opaque marks writes whose targets cannot be seen in the text.
	Opaque bool
	// Chain is set for COMMIT AND CHAIN and ROLLBACK AND CHAIN, which open
	// a new transaction block right away.
	Chain bool
	// NoTxnBlock marks statements PostgreSQL refuses to run inside a
	// transaction block or a multi-statement query (VACUUM, CREATE
	// DATABASE, CREATE INDEX CONCURRENTLY and similar).
	NoTxnBlock bool
	// NeedsBlock marks statements that fail outside a transaction block
	// (LOCK, DECLARE without HOLD). A multi-statement query is an implicit
	// block, so prefixing such a statement with another one changes its
	// outcome.
	NeedsBlock bool
	// Offset and Length locate the statement in the script, in bytes. The
	// range starts right after the previous semicolon, so it includes
	// leading whitespace and comments.
	Offset int
	Length int
}

// Script is the result of analyzing one query string.
type Script struct {
	Statements []Statement
}

// HasWrite reports whether any statement writes.
func (s *Script) HasWrite() bool {
	for i := range s.Statements {
		if s.Statements[i].Kind == KindWrite {
			return true
		}
	}
	return false
}

// ErrParse wraps errors reported by the PostgreSQL parser.
var ErrParse = errors.New("sqlinfo: parse")

// Parse analyzes sql without caching. Most callers should use an Analyzer.
func Parse(sql string) (*Script, error) {
	tree, err := pg_query.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrParse, err)
	}
	stmts := tree.GetStmts()
	script := &Script{Statements: make([]Statement, 0, len(stmts))}
	for _, raw := range stmts {
		st := classify(raw.GetStmt())
		st.Offset = int(raw.GetStmtLocation())
		st.Length = int(raw.GetStmtLen())
		if st.Length == 0 {
			// The parser reports length 0 for "rest of the string".
			st.Length = len(sql) - st.Offset
		}
		script.Statements = append(script.Statements, st)
	}
	return script, nil
}

func classify(n *pg_query.Node) Statement {
	if n == nil {
		return Statement{Kind: KindUnknown}
	}
	switch node := n.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return classifySelect(node.SelectStmt)
	case *pg_query.Node_InsertStmt:
		st := write(node.InsertStmt.GetRelation())
		st.Tables = append(st.Tables, cteWrites(node.InsertStmt.GetWithClause())...)
		return st
	case *pg_query.Node_UpdateStmt:
		st := write(node.UpdateStmt.GetRelation())
		st.Tables = append(st.Tables, cteWrites(node.UpdateStmt.GetWithClause())...)
		return st
	case *pg_query.Node_DeleteStmt:
		st := write(node.DeleteStmt.GetRelation())
		st.Tables = append(st.Tables, cteWrites(node.DeleteStmt.GetWithClause())...)
		return st
	case *pg_query.Node_MergeStmt:
		st := write(node.MergeStmt.GetRelation())
		st.Tables = append(st.Tables, cteWrites(node.MergeStmt.GetWithClause())...)
		return st
	case *pg_query.Node_CopyStmt:
		c := node.CopyStmt
		if c.GetIsFrom() {
			return write(c.GetRelation())
		}
		return Statement{Kind: KindRead}
	case *pg_query.Node_TruncateStmt:
		st := Statement{Kind: KindWrite}
		for _, r := range node.TruncateStmt.GetRelations() {
			if rv := r.GetRangeVar(); rv != nil {
				st.Tables = append(st.Tables, relName(rv))
			}
		}
		return st
	case *pg_query.Node_ExplainStmt:
		if explainAnalyze(node.ExplainStmt) {
			inner := classify(node.ExplainStmt.GetQuery())
			inner.NoTxnBlock = false
			return inner
		}
		return Statement{Kind: KindRead}
	case *pg_query.Node_TransactionStmt:
		return classifyTxn(node.TransactionStmt)
	case *pg_query.Node_ExecuteStmt, *pg_query.Node_CallStmt, *pg_query.Node_DoStmt:
		return Statement{Kind: KindWrite, Opaque: true}
	case *pg_query.Node_VariableShowStmt:
		return Statement{Kind: KindRead}
	case *pg_query.Node_LockStmt:
		return Statement{Kind: KindUtility, NeedsBlock: true}
	case *pg_query.Node_DeclareCursorStmt:
		// CURSOR_OPT_HOLD in parsenodes.h.
		const cursorOptHold = 0x0020
		return Statement{Kind: KindUtility, NeedsBlock: node.DeclareCursorStmt.GetOptions()&cursorOptHold == 0}
	case *pg_query.Node_VariableSetStmt, *pg_query.Node_ListenStmt, *pg_query.Node_UnlistenStmt,
		*pg_query.Node_NotifyStmt, *pg_query.Node_FetchStmt,
		*pg_query.Node_ClosePortalStmt, *pg_query.Node_PrepareStmt, *pg_query.Node_DeallocateStmt,
		*pg_query.Node_DiscardStmt, *pg_query.Node_CheckPointStmt,
		*pg_query.Node_LoadStmt, *pg_query.Node_ConstraintsSetStmt:
		return Statement{Kind: KindUtility}
	case *pg_query.Node_VacuumStmt, *pg_query.Node_CreatedbStmt, *pg_query.Node_DropdbStmt,
		*pg_query.Node_AlterSystemStmt, *pg_query.Node_CreateTableSpaceStmt,
		*pg_query.Node_DropTableSpaceStmt:
		return Statement{Kind: KindUtility, NoTxnBlock: true}
	case *pg_query.Node_IndexStmt:
		return Statement{Kind: KindDDL, NoTxnBlock: node.IndexStmt.GetConcurrent()}
	case *pg_query.Node_ReindexStmt:
		return Statement{Kind: KindDDL, NoTxnBlock: hasOption(node.ReindexStmt.GetParams(), "concurrently")}
	case *pg_query.Node_DropStmt:
		return Statement{Kind: KindDDL, NoTxnBlock: node.DropStmt.GetConcurrent()}
	default:
		return Statement{Kind: KindDDL}
	}
}

func classifySelect(s *pg_query.SelectStmt) Statement {
	if s.GetIntoClause() != nil {
		// SELECT INTO creates a table.
		return Statement{Kind: KindDDL}
	}
	if tables := cteWrites(s.GetWithClause()); len(tables) > 0 {
		return Statement{Kind: KindWrite, Tables: tables}
	}
	return Statement{Kind: KindRead}
}

func classifyTxn(t *pg_query.TransactionStmt) Statement {
	switch t.GetKind() {
	case pg_query.TransactionStmtKind_TRANS_STMT_BEGIN, pg_query.TransactionStmtKind_TRANS_STMT_START:
		return Statement{Kind: KindBegin}
	case pg_query.TransactionStmtKind_TRANS_STMT_COMMIT:
		return Statement{Kind: KindCommit, Chain: t.GetChain()}
	case pg_query.TransactionStmtKind_TRANS_STMT_PREPARE:
		return Statement{Kind: KindCommit}
	case pg_query.TransactionStmtKind_TRANS_STMT_ROLLBACK:
		return Statement{Kind: KindRollback, Chain: t.GetChain()}
	case pg_query.TransactionStmtKind_TRANS_STMT_SAVEPOINT,
		pg_query.TransactionStmtKind_TRANS_STMT_RELEASE,
		pg_query.TransactionStmtKind_TRANS_STMT_ROLLBACK_TO:
		return Statement{Kind: KindSavepoint}
	case pg_query.TransactionStmtKind_TRANS_STMT_COMMIT_PREPARED,
		pg_query.TransactionStmtKind_TRANS_STMT_ROLLBACK_PREPARED:
		return Statement{Kind: KindUtility, NoTxnBlock: true}
	default:
		return Statement{Kind: KindUnknown}
	}
}

func write(rv *pg_query.RangeVar) Statement {
	st := Statement{Kind: KindWrite}
	if rv != nil {
		st.Tables = []string{relName(rv)}
	}
	return st
}

// cteWrites returns the targets of data-modifying statements in WITH,
// including nested WITH clauses of those statements.
func cteWrites(w *pg_query.WithClause) []string {
	if w == nil {
		return nil
	}
	var tables []string
	for _, c := range w.GetCtes() {
		cte := c.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		st := classify(cte.GetCtequery())
		if st.Kind == KindWrite {
			tables = append(tables, st.Tables...)
		}
	}
	return tables
}

func relName(rv *pg_query.RangeVar) string {
	if s := rv.GetSchemaname(); s != "" {
		return s + "." + rv.GetRelname()
	}
	return rv.GetRelname()
}

func explainAnalyze(e *pg_query.ExplainStmt) bool {
	return hasOption(e.GetOptions(), "analyze")
}

// hasOption reports whether a DefElem list turns name on. A bare option
// ("ANALYZE") has no argument and means true.
func hasOption(opts []*pg_query.Node, name string) bool {
	for _, o := range opts {
		d := o.GetDefElem()
		if d == nil || d.GetDefname() != name {
			continue
		}
		arg := d.GetArg()
		if arg == nil {
			return true
		}
		if b := arg.GetBoolean(); b != nil {
			return b.GetBoolval()
		}
		if s := arg.GetString_(); s != nil {
			v := strings.ToLower(s.GetSval())
			return v == "true" || v == "on" || v == "1"
		}
		if i := arg.GetInteger(); i != nil {
			return i.GetIval() != 0
		}
		return true
	}
	return false
}
