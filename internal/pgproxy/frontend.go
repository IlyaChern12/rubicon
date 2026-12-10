package pgproxy

import (
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"go.opentelemetry.io/otel/trace"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/sqlinfo"
)

// maxTrackedStatements bounds the per-session map of prepared statements.
// Statements beyond it are treated as unknown, which only costs an extra
// fence.enter, never a missing one.
const maxTrackedStatements = 10000

// stmtInfo is a prepared statement known from Parse.
type stmtInfo struct {
	text     string
	analyzed bool
	empty    bool
	st       sqlinfo.Statement
}

// rejectQuery replaces a refused simple query. The DO block makes the
// server fail the statement itself, so a transaction block ends up in the
// failed state exactly as after any other statement error; the error is
// then replaced with the gateway's own.
const rejectQuery = "DO $rubicon$BEGIN RAISE EXCEPTION USING ERRCODE = '40001', MESSAGE = 'rubicon: statement rejected by gateway'; END$rubicon$"

// clientLoop reads client messages and writes them, possibly rewritten,
// to the upstream.
func (s *session) clientLoop() error {
	for {
		if s.cfg.IdleTimeout > 0 && s.cr.buffered() == 0 {
			if err := s.client.SetReadDeadline(time.Now().Add(s.cfg.IdleTimeout)); err != nil {
				return fmt.Errorf("set idle deadline: %w", err)
			}
		}
		typ, body, err := s.cr.next()
		if err != nil {
			return fmt.Errorf("read client: %w", err)
		}
		if err := s.onFrontend(typ, body); err != nil {
			return err
		}
		if s.cr.buffered() == 0 {
			if err := s.uw.Flush(); err != nil {
				return fmt.Errorf("flush upstream: %w", err)
			}
		}
	}
}

func (s *session) onFrontend(typ byte, body []byte) error {
	switch typ {
	case 'Q':
		return s.onQuery(body)
	case 'P':
		var m pgproto3.Parse
		if err := m.Decode(body); err != nil {
			return fmt.Errorf("%w: Parse: %w", errProtocol, err)
		}
		if _, known := s.stmts[m.Name]; known || len(s.stmts) < maxTrackedStatements {
			s.stmts[m.Name] = &stmtInfo{text: m.Query}
		}
		s.push(&slot{kind: slotParse})
	case 'B':
		names, ok := cstrings(body, 2)
		if !ok {
			return fmt.Errorf("%w: malformed Bind", errProtocol)
		}
		if len(s.portals) >= maxTrackedStatements {
			// Portals die with their transaction, but the gateway does not
			// track that exactly; drop the stale ones in bulk.
			clear(s.portals)
		}
		s.portals[names[0]] = s.stmts[names[1]]
		s.push(&slot{kind: slotBind})
	case 'D':
		if len(body) < 2 {
			return fmt.Errorf("%w: malformed Describe", errProtocol)
		}
		if body[0] == 'S' {
			s.push(&slot{kind: slotDescribeStmt})
		} else {
			s.push(&slot{kind: slotDescribePortal})
		}
	case 'C':
		if len(body) < 2 {
			return fmt.Errorf("%w: malformed Close", errProtocol)
		}
		name := string(body[1 : len(body)-1])
		if body[0] == 'S' {
			delete(s.stmts, name)
		} else {
			delete(s.portals, name)
		}
		s.push(&slot{kind: slotClose})
	case 'E':
		return s.onExecute(body)
	case 'S':
		if s.txn.status != 'T' && s.txn.status != 'E' && s.txn.entered {
			s.endTxn(&s.txn)
		}
		s.push(&slot{kind: slotSync})
	case 'F':
		s.push(&slot{kind: slotFunc})
	case 'X':
		_ = writeRaw(s.uw, typ, body)
		_ = s.uw.Flush()
		return errTerminated
	}
	return s.forward(typ, body)
}

func (s *session) forward(typ byte, body []byte) error {
	if err := writeRaw(s.uw, typ, body); err != nil {
		return fmt.Errorf("write upstream: %w", err)
	}
	return nil
}

// push queues the expected response of a message about to be sent.
func (s *session) push(sl *slot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sl.kind == slotSync {
		s.skipping = false
		s.pendingExt = false
	} else if s.skipping {
		// The server discards this message; nothing will come back for it.
		return
	}
	switch sl.kind {
	case slotSync, slotQuery, slotFunc:
		s.outstanding++
	case slotExecute:
		s.pendingExt = true
	}
	s.queue = append(s.queue, sl)
}

func (s *session) observeLatency(start time.Time) {
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.AddedLatency.WithLabelValues(contracts.ProtocolPostgres).Observe(time.Since(start).Seconds())
	}
}

// queryPlan is the rewrite of one simple query.
type queryPlan struct {
	offsets  []int
	prefixes []string
	mask     []bool
	reject   *pgproto3.ErrorResponse
	// rollback replaces the query with ROLLBACK instead of a failing
	// statement: a refused commit must end the transaction.
	rollback bool
	next     txnState
	// spans were started for transactions of this query; a refused query
	// never runs them.
	spans []trace.Span
}

func (s *session) onQuery(body []byte) error {
	start := time.Now()
	defer s.observeLatency(start)
	if len(body) == 0 || body[len(body)-1] != 0 {
		return fmt.Errorf("%w: malformed Query", errProtocol)
	}
	text := string(body[:len(body)-1])
	s.syncTxn()
	q := &slot{kind: slotQuery}
	script, err := s.cfg.Analyzer.Analyze(text)
	if err != nil || len(script.Statements) == 0 {
		// The server parses the whole string before running any of it, so
		// a string that does not parse runs nothing and needs no fence.
		s.push(q)
		return s.forward('Q', body)
	}
	plan, err := s.planQuery(script)
	if err != nil {
		return err
	}
	if plan.reject != nil {
		for _, sp := range plan.spans {
			sp.End()
		}
		q.replace = plan.reject
		replacement := rejectQuery
		switch {
		case plan.rollback:
			replacement = "ROLLBACK"
			s.endTxn(&s.txn)
		case s.txn.status == 'T':
			s.txn.status = 'E'
		default:
			s.endTxn(&s.txn)
		}
		s.push(q)
		return s.sendUpstream(&pgproto3.Query{String: replacement})
	}
	s.txn = plan.next
	q.mask = plan.mask
	s.push(q)
	if len(plan.offsets) == 0 {
		return s.forward('Q', body)
	}
	return s.sendUpstream(&pgproto3.Query{String: insertAt(text, plan.offsets, plan.prefixes)})
}

// planQuery walks the statements of a simple query the way the server
// will run them and puts fence.enter before the first statement of every
// transaction. Several statements in one Query run in one implicit
// transaction unless BEGIN, COMMIT or ROLLBACK split it.
func (s *session) planQuery(script *sqlinfo.Script) (queryPlan, error) {
	plan := queryPlan{next: s.txn, mask: make([]bool, 0, len(script.Statements)+1)}
	cur := &plan.next
	for i := range script.Statements {
		st := &script.Statements[i]
		switch st.Kind {
		case sqlinfo.KindBegin:
			if cur.status == 'I' {
				cur.status = 'T'
			}
		case sqlinfo.KindCommit:
			if rej := s.precommit(cur); rej != nil {
				plan.reject, plan.rollback = rej, true
				return plan, nil
			}
			s.endTxn(cur)
			if st.Chain {
				cur.status = 'T'
			}
		case sqlinfo.KindRollback:
			s.endTxn(cur)
			if st.Chain {
				cur.status = 'T'
			}
		case sqlinfo.KindSavepoint:
		default:
			if st.NoTxnBlock || cur.status == 'E' || (st.NeedsBlock && cur.status == 'I' && !cur.entered) {
				break
			}
			if !cur.entered {
				call, err := s.enter(cur)
				if err != nil {
					return plan, err
				}
				plan.spans = append(plan.spans, cur.span)
				sql, err := call.sql(s.standardStrings.Load())
				if err != nil {
					return plan, err
				}
				plan.offsets = append(plan.offsets, st.Offset)
				plan.prefixes = append(plan.prefixes, sql)
				plan.mask = append(plan.mask, true)
			}
			if rej := s.noteWrite(cur, st); rej != nil {
				plan.reject = rej
				return plan, nil
			}
		}
		plan.mask = append(plan.mask, false)
	}
	if cur.status == 'I' && cur.entered {
		// The implicit transaction commits when the query ends, so this is
		// the last moment to check the locks.
		if rej := s.precommit(cur); rej != nil {
			plan.reject = rej
			return plan, nil
		}
		s.endTxn(cur)
	}
	return plan, nil
}

// statement returns the classification of the statement bound to portal.
func (s *session) statement(portal string) sqlinfo.Statement {
	info := s.portals[portal]
	if info == nil {
		return sqlinfo.Statement{Kind: sqlinfo.KindUnknown}
	}
	if !info.analyzed {
		info.analyzed = true
		script, err := s.cfg.Analyzer.Analyze(info.text)
		switch {
		case err != nil:
			info.st = sqlinfo.Statement{Kind: sqlinfo.KindUnknown}
		case len(script.Statements) == 0:
			info.empty = true
		default:
			info.st = script.Statements[0]
		}
	}
	if info.empty {
		return sqlinfo.Statement{Kind: sqlinfo.KindUtility, NoTxnBlock: true}
	}
	return info.st
}

func (s *session) onExecute(body []byte) error {
	start := time.Now()
	defer s.observeLatency(start)
	var m pgproto3.Execute
	if err := m.Decode(body); err != nil {
		return fmt.Errorf("%w: Execute: %w", errProtocol, err)
	}
	s.syncTxn()
	st := s.statement(m.Portal)
	t := &s.txn
	switch st.Kind {
	case sqlinfo.KindBegin:
		if t.status == 'I' {
			t.status = 'T'
		}
	case sqlinfo.KindCommit:
		if rej := s.precommit(t); rej != nil {
			s.endTxn(t)
			return s.rejectCommit(rej)
		}
		s.endTxn(t)
		if st.Chain {
			t.status = 'T'
		}
	case sqlinfo.KindRollback:
		s.endTxn(t)
		if st.Chain {
			t.status = 'T'
		}
	case sqlinfo.KindSavepoint:
	default:
		if t.status == 'E' || st.NoTxnBlock || (st.NeedsBlock && t.status == 'I' && !t.entered) {
			break
		}
		if !t.entered {
			if err := s.injectEnter(t); err != nil {
				return err
			}
		}
		if rej := s.noteWrite(t, &st); rej != nil {
			if t.status == 'T' {
				t.status = 'E'
			}
			return s.rejectExecute(rej)
		}
		if t.status == 'I' && st.Kind == sqlinfo.KindWrite {
			// Outside a block the implicit transaction commits at Sync, and
			// the gateway cannot step in between; check before the write.
			if rej := s.precommit(t); rej != nil {
				return s.rejectExecute(rej)
			}
		}
	}
	s.push(&slot{kind: slotExecute})
	return s.forward('E', body)
}

func (s *session) nextName(kind string) string {
	s.nameSeq++
	return gatewayName(kind, s.nameSeq)
}

// injectEnter sends fence.enter through the extended protocol right
// before the client's Execute. A named statement and portal are used so
// that the client's unnamed statement and portal survive; the statement
// is closed right after Bind because statements, unlike portals, outlive
// the transaction.
func (s *session) injectEnter(t *txnState) error {
	call, err := s.enter(t)
	if err != nil {
		return err
	}
	stmt, portal := s.nextName("s"), s.nextName("p")
	msgs := []struct {
		kind slotKind
		msg  encoder
	}{
		{slotParse, &pgproto3.Parse{Name: stmt, Query: contracts.FenceEnterQuery}},
		{slotBind, &pgproto3.Bind{
			DestinationPortal: portal,
			PreparedStatement: stmt,
			Parameters:        [][]byte{[]byte(call.client), []byte(call.epochs), []byte(call.via)},
		}},
		{slotClose, &pgproto3.Close{ObjectType: 'S', Name: stmt}},
		{slotExecute, &pgproto3.Execute{Portal: portal}},
		{slotClose, &pgproto3.Close{ObjectType: 'P', Name: portal}},
	}
	for _, m := range msgs {
		s.push(&slot{kind: m.kind, ours: true})
		if err := s.sendUpstream(m.msg); err != nil {
			return err
		}
	}
	return nil
}

// rejectExecute replaces the client's Execute with an Execute of a portal
// that does not exist. The server fails it and skips to Sync, as it would
// after a failed statement, and the upstream loop shows the client rej in
// place of that error.
func (s *session) rejectExecute(rej *pgproto3.ErrorResponse) error {
	s.push(&slot{kind: slotExecute, ours: true, replace: rej})
	return s.sendUpstream(&pgproto3.Execute{Portal: s.nextName("none")})
}

// rejectCommit replaces COMMIT with ROLLBACK, shows rej instead of its
// result and then fails on purpose so that the server skips the rest of
// the pipeline up to Sync.
func (s *session) rejectCommit(rej *pgproto3.ErrorResponse) error {
	stmt, portal := s.nextName("s"), s.nextName("p")
	msgs := []struct {
		sl  *slot
		msg encoder
	}{
		{&slot{kind: slotParse, ours: true}, &pgproto3.Parse{Name: stmt, Query: "ROLLBACK"}},
		{&slot{kind: slotBind, ours: true}, &pgproto3.Bind{DestinationPortal: portal, PreparedStatement: stmt}},
		{&slot{kind: slotClose, ours: true}, &pgproto3.Close{ObjectType: 'S', Name: stmt}},
		{&slot{kind: slotExecute, ours: true, replace: rej}, &pgproto3.Execute{Portal: portal}},
		{&slot{kind: slotExecute, ours: true, swallowErr: true}, &pgproto3.Execute{Portal: s.nextName("none")}},
	}
	for _, m := range msgs {
		s.push(m.sl)
		if err := s.sendUpstream(m.msg); err != nil {
			return err
		}
	}
	return nil
}

var errUnexpected = errors.New("pgproxy: unexpected upstream message")
