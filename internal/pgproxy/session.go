package pgproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

var (
	errTerminated = errors.New("client terminated the session")
	errDrained    = errors.New("session drained for shutdown")
	errProtocol   = errors.New("pgproxy: protocol violation")
)

// session is one client connection and its upstream connection.
//
// Two goroutines move messages: the client loop reads the client, decides
// where fence.enter goes and writes the upstream; the upstream loop reads
// the upstream, removes the responses to the gateway's own messages and
// writes the client. The queue of expected responses (slots) ties them
// together.
type session struct {
	srv    *Server
	cfg    *Config
	logger *slog.Logger

	// raw is the accepted connection; client may wrap it in TLS or PROXY
	// protocol handling.
	raw    net.Conn
	client net.Conn
	cr     *msgReader
	cw     *bufio.Writer

	up net.Conn
	ur *msgReader
	uw *bufio.Writer

	clientID contracts.ClientID
	user     string
	database string
	keyPID   uint32
	keySec   []byte

	// standardStrings mirrors standard_conforming_strings of the upstream.
	standardStrings atomic.Bool

	mu sync.Mutex
	// queue holds the responses the upstream still owes, oldest first.
	queue []*slot
	// outstanding counts Sync, Query and FunctionCall messages without
	// their ReadyForQuery yet.
	outstanding int
	// pendingExt is set while extended-protocol messages were sent after
	// the last Sync: an implicit transaction may be open.
	pendingExt bool
	// skipping is set after an extended-protocol error until the client
	// sends Sync: the server ignores everything in between, so no slots
	// are queued for it.
	skipping bool
	// txStatus is the status byte of the last ReadyForQuery.
	txStatus byte

	// Client loop state.
	txn      txnState
	stmts    map[string]*stmtInfo
	portals  map[string]*stmtInfo
	nameSeq  uint64
	uscratch []byte

	// Upstream loop state.
	cscratch []byte
	txnSeen  bool
	txnError bool
	txnRej   bool

	sessCtx  context.Context
	sessSpan trace.Span

	closeOnce sync.Once
}

func newSession(srv *Server, conn net.Conn) *session {
	return &session{
		srv:      srv,
		cfg:      &srv.cfg,
		logger:   srv.cfg.Logger,
		raw:      conn,
		client:   conn,
		cr:       newMsgReader(conn, srv.cfg.MaxMessageBytes),
		cw:       bufio.NewWriterSize(conn, 32<<10),
		txStatus: 'I',
		txn:      txnState{status: 'I'},
		stmts:    make(map[string]*stmtInfo),
		portals:  make(map[string]*stmtInfo),
	}
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		_ = s.raw.Close()
		s.mu.Lock()
		up := s.up
		s.mu.Unlock()
		if up != nil {
			_ = up.Close()
		}
	})
}

// serve runs the whole session; it never panics.
func (s *session) serve(ctx context.Context) {
	defer s.close()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("pgproxy session panic", slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
		}
	}()
	if err := s.handshake(ctx); err != nil {
		if !errors.Is(err, errCancelRequest) && !isClosed(err) {
			s.logger.Info("pgproxy handshake failed",
				slog.String("remote", s.client.RemoteAddr().String()), slog.Any("error", err))
		}
		return
	}
	defer s.srv.unregisterCancel(s.keyPID, s.keySec)
	defer s.sessSpan.End()
	if s.srv.draining.Load() {
		// Shutdown began during the handshake and could not see the
		// session as idle yet.
		return
	}

	errc := make(chan error, 2)
	go s.loop(errc, s.clientLoop)
	go s.loop(errc, s.upstreamLoop)
	err := <-errc
	s.close()
	<-errc
	s.endTxn(&s.txn)
	if err != nil && !errors.Is(err, errTerminated) && !errors.Is(err, errDrained) && !isClosed(err) {
		s.logger.Info("pgproxy session ended", slog.String("client_id", string(s.clientID)), slog.Any("error", err))
	}
}

func (s *session) loop(errc chan<- error, fn func() error) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("pgproxy session panic", slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
			errc <- fmt.Errorf("panic: %v", r)
		}
	}()
	errc <- fn()
}

func isClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF)
}

var errCancelRequest = errors.New("cancel request handled")

// handshake runs startup, authentication and the upstream login.
func (s *session) handshake(ctx context.Context) error {
	deadline := time.Now().Add(s.cfg.HandshakeTimeout)
	if err := s.client.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set deadline: %w", err)
	}
	if s.cfg.ProxyProtocol != nil {
		pc, _, err := s.cfg.ProxyProtocol.Accept(s.client)
		if err != nil {
			return fmt.Errorf("proxy protocol: %w", err)
		}
		s.client = pc
		s.cr = newMsgReader(pc, s.cfg.MaxMessageBytes)
		s.cw = bufio.NewWriterSize(pc, 32<<10)
		if err := s.client.SetDeadline(deadline); err != nil {
			return fmt.Errorf("set deadline: %w", err)
		}
	}
	params, err := s.startup(ctx)
	if err != nil {
		return err
	}
	s.user, s.database = params["user"], params["database"]
	if s.database == "" {
		s.database = s.user
	}
	if _, repl := params["replication"]; repl {
		return s.fail(fatal("0A000", "replication connections are not supported by the gateway"))
	}
	id, err := s.cfg.ClientID.ClientID(s.client)
	if err != nil {
		return s.fail(fatal("28000", "cannot identify client"), err)
	}
	if _, err := quoteLiteral(string(id), true); err != nil || id == "" {
		return s.fail(fatal("28000", "cannot identify client"), fmt.Errorf("client id %q: %w", id, err))
	}
	s.clientID = id

	if err := s.authenticate(); err != nil {
		return err
	}

	upCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	forward := make(map[string]string, len(params))
	for k, v := range params {
		if k != "user" && k != "database" {
			forward[k] = v
		}
	}
	up, err := s.cfg.Upstream.Connect(upCtx, s.user, s.database, forward)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && !strings.HasPrefix(pgErr.Code, "28") {
			return s.fail(fatal(pgErr.Code, pgErr.Message), err)
		}
		// Authentication problems upstream are the gateway's
		// misconfiguration; the client must not learn about backend roles.
		return s.fail(fatal("08006", "upstream connection failed"), err)
	}
	s.mu.Lock()
	s.up = up.Conn
	s.mu.Unlock()
	s.ur = newMsgReader(up.Conn, s.cfg.MaxMessageBytes)
	s.uw = bufio.NewWriterSize(up.Conn, 32<<10)
	s.standardStrings.Store(up.ParameterStatuses["standard_conforming_strings"] != "off")

	pid, secret, err := s.srv.registerCancel(cancelTarget{pid: up.PID, secret: up.SecretKey})
	if err != nil {
		return s.fail(fatal("53000", "cannot allocate backend key"), err)
	}
	s.keyPID, s.keySec = pid, secret

	for _, name := range slices.Sorted(maps.Keys(up.ParameterStatuses)) {
		if err := s.sendClient(&pgproto3.ParameterStatus{Name: name, Value: up.ParameterStatuses[name]}); err != nil {
			return err
		}
	}
	if err := s.sendClient(&pgproto3.BackendKeyData{ProcessID: pid, SecretKey: secret}); err != nil {
		return err
	}
	status := up.TxStatus
	if status == 0 {
		status = 'I'
	}
	s.mu.Lock()
	s.txStatus = status
	s.mu.Unlock()
	if err := s.sendClient(&pgproto3.ReadyForQuery{TxStatus: status}); err != nil {
		return err
	}
	if err := s.cw.Flush(); err != nil {
		return fmt.Errorf("flush client: %w", err)
	}
	if err := s.client.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear deadline: %w", err)
	}
	s.sessCtx, s.sessSpan = s.cfg.Tracer.Start(context.WithoutCancel(ctx), "pgproxy.session",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("db.user", s.user), attribute.String("db.name", s.database)))
	return nil
}

// startup reads the startup packet, answering SSL and GSS encryption
// requests and handling cancel requests on the way.
func (s *session) startup(ctx context.Context) (map[string]string, error) {
	for {
		body, err := s.cr.startup()
		if err != nil {
			return nil, fmt.Errorf("read startup: %w", err)
		}
		code := binary.BigEndian.Uint32(body[:4])
		switch {
		case code == codeSSL:
			if s.cr.buffered() > 0 {
				// Data sent before the TLS handshake could be injected by a
				// man in the middle (CVE-2021-23214).
				return nil, fmt.Errorf("%w: data after SSLRequest", errProtocol)
			}
			if s.cfg.TLS == nil {
				if err := s.writeClientRaw([]byte{'N'}); err != nil {
					return nil, err
				}
				continue
			}
			if err := s.writeClientRaw([]byte{'S'}); err != nil {
				return nil, err
			}
			tc := tls.Server(s.client, s.cfg.TLS)
			if err := tc.HandshakeContext(ctx); err != nil {
				return nil, fmt.Errorf("tls handshake: %w", err)
			}
			s.client = tc
			s.cr = newMsgReader(tc, s.cfg.MaxMessageBytes)
			s.cw = bufio.NewWriterSize(tc, 32<<10)
		case code == codeGSSENC:
			if err := s.writeClientRaw([]byte{'N'}); err != nil {
				return nil, err
			}
		case code == codeCancel:
			var req pgproto3.CancelRequest
			if err := req.Decode(body); err != nil {
				return nil, fmt.Errorf("decode cancel: %w", err)
			}
			s.srv.cancel(ctx, req.ProcessID, req.SecretKey)
			return nil, errCancelRequest
		case code>>16 == protoMajor3:
			params, unrecognized, err := parseStartup(body[4:])
			if err != nil {
				return nil, s.fail(fatal("08P01", "invalid startup packet"), err)
			}
			if code&0xffff != 0 || len(unrecognized) > 0 {
				if err := s.sendClient(&pgproto3.NegotiateProtocolVersion{NewestMinorProtocol: 0, UnrecognizedOptions: unrecognized}); err != nil {
					return nil, err
				}
			}
			if params["user"] == "" {
				return nil, s.fail(fatal("28000", "no PostgreSQL user name specified in startup packet"))
			}
			return params, nil
		default:
			return nil, s.fail(fatal("0A000", "unsupported frontend protocol"), fmt.Errorf("protocol code %d", code))
		}
	}
}

// parseStartup splits the parameter list of a StartupMessage. Options
// with the _pq_. prefix are protocol extensions the gateway does not
// implement; they are reported back in NegotiateProtocolVersion.
func parseStartup(b []byte) (params map[string]string, unrecognized []string, err error) {
	params = make(map[string]string)
	for len(b) > 0 && b[0] != 0 {
		kv, ok := cstrings(b, 2)
		if !ok {
			return nil, nil, fmt.Errorf("%w: unterminated startup parameter", errProtocol)
		}
		b = b[len(kv[0])+len(kv[1])+2:]
		if strings.HasPrefix(kv[0], "_pq_.") {
			unrecognized = append(unrecognized, kv[0])
			continue
		}
		params[kv[0]] = kv[1]
	}
	if len(b) != 1 {
		return nil, nil, fmt.Errorf("%w: startup packet not terminated", errProtocol)
	}
	return params, unrecognized, nil
}

// authenticate runs SCRAM-SHA-256 against the gateway's verifiers.
func (s *session) authenticate() error {
	sc := newScramServer(s.cfg.Auth, s.user, s.srv.fakeKey)
	if err := s.sendClient(&pgproto3.AuthenticationSASL{AuthMechanisms: []string{scramMechanism}}); err != nil {
		return err
	}
	if err := s.cw.Flush(); err != nil {
		return fmt.Errorf("flush client: %w", err)
	}
	authFailed := func(err error) error {
		return s.fail(fatal("28P01", fmt.Sprintf("password authentication failed for user %q", s.user)), err)
	}
	typ, body, err := s.cr.next()
	if err != nil {
		return fmt.Errorf("read SASL initial response: %w", err)
	}
	var initial pgproto3.SASLInitialResponse
	if typ != 'p' || initial.Decode(body) != nil {
		return authFailed(fmt.Errorf("%w: expected SASLInitialResponse", errProtocol))
	}
	if initial.AuthMechanism != scramMechanism {
		return authFailed(fmt.Errorf("unsupported SASL mechanism %q", initial.AuthMechanism))
	}
	serverFirst, err := sc.first(initial.Data)
	if err != nil {
		return authFailed(err)
	}
	if err := s.sendClient(&pgproto3.AuthenticationSASLContinue{Data: serverFirst}); err != nil {
		return err
	}
	if err := s.cw.Flush(); err != nil {
		return fmt.Errorf("flush client: %w", err)
	}
	typ, body, err = s.cr.next()
	if err != nil {
		return fmt.Errorf("read SASL response: %w", err)
	}
	var resp pgproto3.SASLResponse
	if typ != 'p' || resp.Decode(body) != nil {
		return authFailed(fmt.Errorf("%w: expected SASLResponse", errProtocol))
	}
	serverFinal, err := sc.final(resp.Data)
	if err != nil {
		return authFailed(err)
	}
	if err := s.sendClient(&pgproto3.AuthenticationSASLFinal{Data: serverFinal}); err != nil {
		return err
	}
	return s.sendClient(&pgproto3.AuthenticationOk{})
}

// fail sends a FATAL error to the client and returns cause, or a generic
// error when no cause is given.
func (s *session) fail(e *pgproto3.ErrorResponse, cause ...error) error {
	if err := s.sendClient(e); err == nil {
		_ = s.cw.Flush()
	}
	if len(cause) > 0 && cause[0] != nil {
		return fmt.Errorf("%s: %w", e.Message, cause[0])
	}
	return errors.New(e.Message)
}

func fatal(code, msg string) *pgproto3.ErrorResponse {
	return &pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: code, Message: msg}
}

func (s *session) writeClientRaw(b []byte) error {
	if _, err := s.cw.Write(b); err != nil {
		return fmt.Errorf("write client: %w", err)
	}
	if err := s.cw.Flush(); err != nil {
		return fmt.Errorf("flush client: %w", err)
	}
	return nil
}

// sendClient encodes msg into the client buffer. After the handshake only
// the upstream loop calls it.
func (s *session) sendClient(msg encoder) error {
	if err := writeMsg(s.cw, &s.cscratch, msg); err != nil {
		return fmt.Errorf("write client: %w", err)
	}
	return nil
}

// sendUpstream encodes msg into the upstream buffer. Only the client loop
// calls it.
func (s *session) sendUpstream(msg encoder) error {
	if err := writeMsg(s.uw, &s.uscratch, msg); err != nil {
		return fmt.Errorf("write upstream: %w", err)
	}
	return nil
}

// drainIfIdle closes the session if it is between transactions with no
// requests in flight. Busy sessions close themselves on their next idle
// ReadyForQuery.
func (s *session) drainIfIdle() {
	s.mu.Lock()
	idle := s.up != nil && s.idleLocked()
	s.mu.Unlock()
	if idle {
		s.close()
	}
}

func (s *session) idleLocked() bool {
	return s.outstanding == 0 && !s.pendingExt && s.txStatus == 'I'
}
