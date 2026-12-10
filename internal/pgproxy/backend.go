package pgproxy

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// slotKind is the kind of response a sent message expects.
type slotKind uint8

const (
	slotParse slotKind = iota + 1
	slotBind
	slotClose
	slotDescribeStmt
	slotDescribePortal
	slotExecute
	slotSync
	slotQuery
	slotFunc
)

// slot is one expected response group.
type slot struct {
	kind slotKind
	// ours marks messages the gateway added; their responses are dropped.
	ours bool
	// swallowErr drops the error of a deliberately failing message.
	swallowErr bool
	// replace is shown to the client instead of the outcome of this
	// message: in place of the error or CommandComplete of an Execute, and
	// before ReadyForQuery of a Query whose other output is dropped.
	replace *pgproto3.ErrorResponse
	// mask tells for each statement of a simple query whether the gateway
	// added it.
	mask    []bool
	stmt    int
	emitted bool
}

func (s *session) head() *slot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil
	}
	return s.queue[0]
}

func (s *session) pop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue[0] = nil
	s.queue = s.queue[1:]
}

// upstreamLoop reads upstream messages and writes the client's share of
// them to the client.
func (s *session) upstreamLoop() error {
	for {
		typ, body, err := s.ur.next()
		if err != nil {
			return fmt.Errorf("read upstream: %w", err)
		}
		if err := s.onBackend(typ, body); err != nil {
			return err
		}
		if s.ur.buffered() == 0 {
			if err := s.cw.Flush(); err != nil {
				return fmt.Errorf("flush client: %w", err)
			}
		}
	}
}

func (s *session) toClient(typ byte, body []byte) error {
	if err := writeRaw(s.cw, typ, body); err != nil {
		return fmt.Errorf("write client: %w", err)
	}
	return nil
}

func (s *session) onBackend(typ byte, body []byte) error {
	h := s.head()
	switch typ {
	case 'A':
		return s.toClient(typ, body)
	case 'S':
		if kv, ok := cstrings(body, 2); ok && kv[0] == "standard_conforming_strings" {
			s.standardStrings.Store(kv[1] != "off")
		}
		return s.toClient(typ, body)
	case 'N':
		if h != nil && h.kind == slotQuery && h.replace != nil {
			// ROLLBACK outside a block warns; the client did not send it.
			return nil
		}
		return s.toClient(typ, body)
	}
	if h == nil {
		// Only a FATAL error or a server-initiated message can come
		// unasked; pass it on and let the connection end.
		return s.toClient(typ, body)
	}
	switch h.kind {
	case slotQuery:
		return s.onQueryResponse(h, typ, body)
	case slotFunc:
		if typ == 'E' {
			s.txnError = true
			s.inspectError(body)
		}
		if err := s.toClient(typ, body); err != nil {
			return err
		}
		if typ == 'Z' {
			s.pop()
			return s.readyForQuery(body)
		}
		return nil
	}
	if typ == 'E' {
		return s.onExtendedError(h, body)
	}
	switch h.kind {
	case slotParse, slotBind, slotClose:
		if !expect(typ, h.kind) {
			return s.desync(h, typ)
		}
		s.pop()
	case slotDescribeStmt:
		switch typ {
		case 't':
		case 'T', 'n':
			s.pop()
		default:
			return s.desync(h, typ)
		}
	case slotDescribePortal:
		if typ != 'T' && typ != 'n' {
			return s.desync(h, typ)
		}
		s.pop()
	case slotExecute:
		s.txnSeen = true
		switch typ {
		case 'C', 'I', 's':
			s.pop()
			if h.replace != nil {
				s.txnRej = true
				return s.sendClient(h.replace)
			}
		case 'D', 'G', 'H', 'W', 'd', 'c':
		default:
			return s.desync(h, typ)
		}
	case slotSync:
		if typ != 'Z' {
			return s.desync(h, typ)
		}
		s.pop()
		if err := s.toClient(typ, body); err != nil {
			return err
		}
		return s.readyForQuery(body)
	}
	if h.ours {
		return nil
	}
	return s.toClient(typ, body)
}

func expect(typ byte, k slotKind) bool {
	switch k {
	case slotParse:
		return typ == '1'
	case slotBind:
		return typ == '2'
	case slotClose:
		return typ == '3'
	default:
		return false
	}
}

// desync means the response stream no longer matches what was sent.
// Continuing could hide a response from the client or show it one of the
// gateway's, so the session ends.
func (s *session) desync(h *slot, typ byte) error {
	return fmt.Errorf("%w: %q while waiting for slot kind %d", errUnexpected, typ, h.kind)
}

// onExtendedError handles an ErrorResponse to an extended-protocol
// message. The server now skips everything up to Sync, so the slots of
// skipped messages are dropped as well.
func (s *session) onExtendedError(h *slot, body []byte) error {
	s.mu.Lock()
	i := 0
	for i < len(s.queue) && s.queue[i].kind != slotSync {
		s.queue[i] = nil
		i++
	}
	s.queue = s.queue[i:]
	if len(s.queue) == 0 {
		s.skipping = true
	}
	s.mu.Unlock()

	s.txnSeen = true
	switch {
	case h.replace != nil:
		s.txnRej = true
		return s.sendClient(h.replace)
	case h.swallowErr:
		return nil
	default:
		s.txnError = true
		s.inspectError(body)
		return s.toClient('E', body)
	}
}

func (s *session) onQueryResponse(h *slot, typ byte, body []byte) error {
	s.txnSeen = true
	switch typ {
	case 'Z':
		s.pop()
		if h.replace != nil && !h.emitted {
			s.txnRej = true
			if err := s.sendClient(h.replace); err != nil {
				return err
			}
		}
		if err := s.toClient(typ, body); err != nil {
			return err
		}
		return s.readyForQuery(body)
	case 'E':
		if h.replace != nil {
			if !h.emitted {
				h.emitted = true
				s.txnRej = true
				return s.sendClient(h.replace)
			}
			return nil
		}
		s.txnError = true
		s.inspectError(body)
		return s.toClient(typ, body)
	}
	if h.replace != nil {
		return nil
	}
	ours := h.stmt < len(h.mask) && h.mask[h.stmt]
	if typ == 'C' || typ == 'I' {
		h.stmt++
	}
	if ours {
		return nil
	}
	return s.toClient(typ, body)
}

// readyForQuery records the transaction status and closes the session if
// a shutdown waits for it to become idle.
func (s *session) readyForQuery(body []byte) error {
	if len(body) != 1 {
		return fmt.Errorf("%w: ReadyForQuery of %d bytes", errProtocol, len(body))
	}
	s.mu.Lock()
	s.outstanding--
	s.txStatus = body[0]
	idle := s.idleLocked()
	s.mu.Unlock()

	if body[0] == 'I' && s.txnSeen {
		result := contracts.ResultOK
		switch {
		case s.txnRej:
			result = contracts.ResultRejected
		case s.txnError:
			result = contracts.ResultError
		}
		if s.cfg.Metrics != nil {
			s.cfg.Metrics.PGTxn.WithLabelValues(result).Inc()
		}
		s.txnSeen, s.txnError, s.txnRej = false, false, false
	}
	if idle && s.srv.draining.Load() {
		if err := s.cw.Flush(); err != nil {
			return fmt.Errorf("flush client: %w", err)
		}
		return errDrained
	}
	return nil
}

// inspectError hands fence rejections from the server to the recorder.
func (s *session) inspectError(body []byte) {
	if s.cfg.Violations == nil {
		return
	}
	var e pgproto3.ErrorResponse
	if err := e.Decode(body); err != nil {
		s.logger.Warn("decode upstream error", slog.Any("error", err))
		return
	}
	v, ok := violationFromError(e.Code, e.Message, e.Detail)
	if !ok {
		return
	}
	v.At = time.Now().UTC()
	v.GatewayID = s.cfg.GatewayID
	v.ClientID = s.clientID
	s.cfg.Violations.Submit(v)
}
