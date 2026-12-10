package pgproxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/sqlinfo"
)

// reasonPrecommitLockLost is the rejection reason of a failed pre-commit
// check. It is not a fence violation, so it is not in the contract list of
// violation reasons.
const reasonPrecommitLockLost = "precommit_lock_lost"

// txnState is the client loop's view of the current transaction. It runs
// ahead of the upstream: with pipelining the client may send the next
// transaction before the previous ReadyForQuery arrives, so the state is
// predicted from the statements sent and corrected from ReadyForQuery
// whenever nothing is in flight.
type txnState struct {
	// status is 'I' outside a transaction block (including an implicit
	// transaction of one Query or one Sync group), 'T' inside a block and
	// 'E' in a failed block.
	status byte
	// entered is set once fence.enter has been sent in this transaction.
	entered bool
	// degraded is set when the lock service was unavailable at
	// fence.enter: the epochs are unknown.
	degraded bool
	epochs   contracts.EpochSet
	// wrote and wroteProtect track writes to protected tables.
	wrote        bool
	wroteProtect bool
	failClosed   bool

	ctx  context.Context
	span trace.Span
}

// syncTxn corrects the predicted state from the last ReadyForQuery when
// the upstream has answered everything sent so far.
func (s *session) syncTxn() {
	s.mu.Lock()
	settled := s.outstanding == 0 && !s.pendingExt
	actual := s.txStatus
	s.mu.Unlock()
	if !settled {
		return
	}
	if actual == 'I' && (s.txn.status != 'I' || s.txn.entered) {
		s.endTxn(&s.txn)
	}
	s.txn.status = actual
}

// endTxn finishes the transaction in t.
func (s *session) endTxn(t *txnState) {
	if t.span != nil {
		t.span.End()
	}
	*t = txnState{status: 'I'}
}

// enter prepares the fence.enter call for a new transaction in t.
func (s *session) enter(t *txnState) (fenceCall, error) {
	ctx, span := s.cfg.Tracer.Start(s.sessCtx, "pgproxy.transaction",
		trace.WithAttributes(attribute.String("rubicon.client_id", string(s.clientID))))
	t.ctx, t.span = ctx, span
	t.entered = true
	t.epochs, t.degraded = s.lookupEpochs(ctx)
	if t.degraded {
		span.SetAttributes(attribute.Bool("rubicon.degraded", true))
	}
	ej, err := epochsJSON(t.epochs)
	if err != nil {
		return fenceCall{}, err
	}
	via, err := s.srv.via.sign(s.clientID)
	if err != nil {
		return fenceCall{}, err
	}
	return fenceCall{client: string(s.clientID), epochs: ej, via: via}, nil
}

func (s *session) lookupEpochs(ctx context.Context) (contracts.EpochSet, bool) {
	if s.cfg.Health != nil && !s.cfg.Health.LockServiceAvailable() {
		return nil, true
	}
	if s.cfg.Epochs == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.LockServiceTimeout)
	defer cancel()
	set, err := s.cfg.Epochs.Epochs(ctx, s.clientID)
	if err != nil {
		s.logger.Warn("epoch lookup failed, transaction runs without epochs",
			slog.String("client_id", string(s.clientID)), slog.Any("error", err))
		return nil, true
	}
	return set, false
}

// writeModes reports whether st writes protected tables in protect or
// observe mode.
func (s *session) writeModes(st *sqlinfo.Statement) (protect, observe bool) {
	if st.Kind != sqlinfo.KindWrite {
		return false, false
	}
	if s.cfg.Tables == nil {
		return s.cfg.DefaultMode == contracts.ModeProtect, s.cfg.DefaultMode == contracts.ModeObserve
	}
	for _, table := range st.Tables {
		mode, ok := s.cfg.Tables.TableMode(table)
		if !ok && !strings.Contains(table, ".") {
			// Unqualified names resolve through search_path; mappings name
			// tables with their schema, and services use public.
			mode, ok = s.cfg.Tables.TableMode("public." + table)
		}
		if !ok {
			continue
		}
		if mode == contracts.ModeProtect {
			protect = true
		} else {
			observe = true
		}
	}
	return protect, observe
}

// noteWrite records a write of st in t and applies the fail-closed rule:
// without a trusted lock service a write to a protect table is refused.
func (s *session) noteWrite(t *txnState, st *sqlinfo.Statement) *pgproto3.ErrorResponse {
	protect, observe := s.writeModes(st)
	if !protect && !observe {
		return nil
	}
	t.wrote = true
	if protect {
		t.wroteProtect = true
	}
	if !t.degraded {
		return nil
	}
	table := ""
	if len(st.Tables) > 0 {
		table = st.Tables[0]
	}
	if protect {
		s.emit(t, contracts.EventFailClosed, contracts.ModeProtect, table, map[string]any{"enforced": true})
		s.markSpan(t, contracts.ReasonLockServiceUnavailable)
		return rejection(contracts.ReasonLockServiceUnavailable, map[string]any{"table": table})
	}
	if !t.failClosed {
		t.failClosed = true
		s.emit(t, contracts.EventFailClosed, contracts.ModeObserve, table, map[string]any{"enforced": false})
	}
	return nil
}

// precommit runs the pre-commit check for the transaction in t.
func (s *session) precommit(t *txnState) *pgproto3.ErrorResponse {
	if s.cfg.Locks == nil || t.status == 'E' || !t.entered || !t.wrote || len(t.epochs) == 0 {
		return nil
	}
	ctx, span := s.cfg.Tracer.Start(t.ctx, "pgproxy.precommit_check")
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, s.cfg.LockServiceTimeout)
	defer cancel()
	err := s.cfg.Locks.CheckLocks(ctx, s.clientID, t.epochs, s.cfg.PrecommitMinTTL)
	if err == nil {
		return nil
	}
	details := map[string]any{"error": err.Error()}
	var lost *LockLostError
	if errors.As(err, &lost) {
		details["lock_key"] = string(lost.Key)
		details["lock_reason"] = lost.Reason
		if e, ok := t.epochs[lost.Key]; ok {
			details["epoch"] = e.String()
		}
	} else {
		// The check could not be made; unknown counts as lost.
		details["lock_reason"] = "check_failed"
	}
	span.SetStatus(codes.Error, reasonPrecommitLockLost)
	if !t.wroteProtect {
		details["enforced"] = false
		s.emit(t, contracts.EventPrecommitRollback, contracts.ModeObserve, "", details)
		return nil
	}
	details["enforced"] = true
	s.emit(t, contracts.EventPrecommitRollback, contracts.ModeProtect, "", details)
	s.markSpan(t, reasonPrecommitLockLost)
	return rejection(reasonPrecommitLockLost, details)
}

func (s *session) markSpan(t *txnState, reason string) {
	if t.span != nil {
		t.span.SetStatus(codes.Error, reason)
	}
}

// emit writes a journal event without holding up the session for long.
func (s *session) emit(t *txnState, typ contracts.EventType, mode contracts.Mode, table string, details map[string]any) {
	ev := contracts.Event{
		ID:        newEventID(),
		TS:        time.Now().UTC(),
		Type:      typ,
		GatewayID: s.cfg.GatewayID,
		ClientID:  s.clientID,
		Table:     table,
		Mode:      mode,
		TraceID:   traceID(t.span),
		Details:   details,
	}
	if k, ok := details["lock_key"].(string); ok {
		ev.LockKey = contracts.LockKey(k)
	}
	if e, ok := details["epoch"].(string); ok {
		if parsed, err := contracts.ParseEpoch(e); err == nil {
			ev.Epoch = parsed
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.cfg.Journal.Emit(ctx, ev); err != nil {
		s.logger.Warn("emit journal event", slog.String("type", string(typ)), slog.Any("error", err))
	}
}

func traceID(span trace.Span) string {
	if span == nil {
		return ""
	}
	if sc := span.SpanContext(); sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

// rejection is the error a client gets when the gateway refuses a
// statement or a commit.
func rejection(reason string, details map[string]any) *pgproto3.ErrorResponse {
	d := map[string]any{"reason": reason}
	for k, v := range details {
		d[k] = v
	}
	detail, err := json.Marshal(d)
	if err != nil {
		detail = []byte(`{"reason":"` + reason + `"}`)
	}
	return &pgproto3.ErrorResponse{
		Severity:            "ERROR",
		SeverityUnlocalized: "ERROR",
		Code:                contracts.SQLStateSerializationFailure,
		Message:             contracts.ErrorMessagePrefix + " " + reason,
		Detail:              string(detail),
	}
}
