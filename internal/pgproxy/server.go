package pgproxy

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/journal"
	"github.com/IlyaChern12/rubicon/internal/proxyproto"
	"github.com/IlyaChern12/rubicon/internal/sqlinfo"
)

// ViolationSubmitter accepts violations seen in server errors.
// ViolationRecorder implements it.
type ViolationSubmitter interface {
	Submit(v Violation) bool
}

// Config configures a Server. Fields marked required must be set; the
// rest have working defaults.
type Config struct {
	// GatewayID names this replica in fence.via and journal events. Required.
	GatewayID string
	// ViaSecret signs fence.via marks. Required.
	ViaSecret []byte
	// Auth holds the verifiers clients log in with. Required.
	Auth ClientAuth
	// Upstream connects to PgBouncer. Required.
	Upstream Connector
	// ClientID resolves the ClientID of a connection. Required.
	ClientID ClientIDResolver
	// ProxyProtocol, when set, requires a PROXY header on every connection.
	ProxyProtocol *proxyproto.Config

	// Epochs supplies epochs for fence.enter; nil passes an empty set.
	Epochs EpochSource
	// Locks enables the pre-commit check; nil disables it.
	Locks LockChecker
	// Health reports lock service availability; nil means always available.
	Health HealthState
	// Tables lists protected tables; nil treats every write as a write to a
	// protected table in DefaultMode.
	Tables TablePolicy
	// DefaultMode applies when Tables is nil. Empty means observe.
	DefaultMode contracts.Mode
	// PrecommitMinTTL is δ: a lock that expires sooner fails the check.
	PrecommitMinTTL time.Duration
	// LockServiceTimeout bounds epoch lookups and the pre-commit check.
	// Zero means 100 ms.
	LockServiceTimeout time.Duration

	// Violations receives fence rejections seen in server errors.
	Violations ViolationSubmitter
	// Journal receives precommit_rollback and fail_closed events.
	Journal journal.Sink
	Metrics *contracts.Metrics
	Logger  *slog.Logger
	Tracer  trace.Tracer
	// Analyzer is shared by sessions; nil creates one with defaults.
	Analyzer *sqlinfo.Analyzer

	// TLS enables TLS for clients; nil answers SSLRequest with 'N'.
	TLS *tls.Config

	// MaxConnections limits concurrent sessions. Zero means 1024.
	MaxConnections int
	// MaxMessageBytes limits one protocol message. Zero means 64 MiB.
	MaxMessageBytes int
	// HandshakeTimeout bounds startup, authentication and the upstream
	// login. Zero means 10 seconds.
	HandshakeTimeout time.Duration
	// IdleTimeout closes sessions whose client sends nothing for this
	// long. Zero disables it.
	IdleTimeout time.Duration
}

func (c *Config) setDefaults() error {
	switch {
	case c.GatewayID == "":
		return errors.New("pgproxy: GatewayID is required")
	case len(c.ViaSecret) == 0:
		return errors.New("pgproxy: ViaSecret is required")
	case c.Auth == nil:
		return errors.New("pgproxy: Auth is required")
	case c.Upstream == nil:
		return errors.New("pgproxy: Upstream is required")
	case c.ClientID == nil:
		return errors.New("pgproxy: ClientID is required")
	}
	if c.DefaultMode == "" {
		c.DefaultMode = contracts.ModeObserve
	}
	if !c.DefaultMode.Valid() {
		return fmt.Errorf("pgproxy: invalid default mode %q", c.DefaultMode)
	}
	if c.LockServiceTimeout <= 0 {
		c.LockServiceTimeout = 100 * time.Millisecond
	}
	if c.Journal == nil {
		c.Journal = journal.Discard{}
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Tracer == nil {
		c.Tracer = otel.GetTracerProvider().Tracer("github.com/IlyaChern12/rubicon/internal/pgproxy")
	}
	if c.Analyzer == nil {
		c.Analyzer = sqlinfo.NewAnalyzer(0, 0)
	}
	if c.MaxConnections <= 0 {
		c.MaxConnections = 1024
	}
	if c.MaxMessageBytes <= 0 {
		c.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = 10 * time.Second
	}
	return nil
}

// ErrServerClosed is returned by Serve after Shutdown.
var ErrServerClosed = errors.New("pgproxy: server closed")

// Server accepts PostgreSQL clients and proxies them to the upstream.
type Server struct {
	cfg     Config
	via     viaSigner
	fakeKey []byte
	slots   chan struct{}

	draining atomic.Bool
	wg       sync.WaitGroup

	mu        sync.Mutex
	listeners map[net.Listener]struct{}
	sessions  map[*session]struct{}
	cancels   map[[8]byte]cancelTarget
}

type cancelTarget struct {
	pid    uint32
	secret []byte
}

// New validates cfg and returns a server.
func New(cfg Config) (*Server, error) {
	if err := cfg.setDefaults(); err != nil {
		return nil, err
	}
	fake := make([]byte, 32)
	if _, err := rand.Read(fake); err != nil {
		return nil, fmt.Errorf("pgproxy: random key: %w", err)
	}
	return &Server{
		cfg:       cfg,
		via:       viaSigner{gatewayID: cfg.GatewayID, secret: cfg.ViaSecret},
		fakeKey:   fake,
		slots:     make(chan struct{}, cfg.MaxConnections),
		listeners: make(map[net.Listener]struct{}),
		sessions:  make(map[*session]struct{}),
		cancels:   make(map[[8]byte]cancelTarget),
	}, nil
}

// Serve accepts connections on ln until ctx is done or Shutdown is called.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.draining.Load() {
		return ErrServerClosed
	}
	s.mu.Lock()
	s.listeners[ln] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.listeners, ln)
		s.mu.Unlock()
	}()
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()

	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.draining.Load() {
				return ErrServerClosed
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				time.Sleep(backoff)
				continue
			}
			return fmt.Errorf("pgproxy: accept: %w", err)
		}
		backoff = 0
		select {
		case s.slots <- struct{}{}:
		default:
			if !s.start(nil, func() { s.refuse(conn, "53300", "sorry, too many clients already") }) {
				_ = conn.Close()
			}
			continue
		}
		sess := newSession(s, conn)
		if !s.start(sess, func() {
			defer func() { <-s.slots }()
			s.serveSession(ctx, sess)
		}) {
			<-s.slots
			_ = conn.Close()
		}
	}
}

// start runs f in a goroutine Shutdown waits for and registers sess, which
// may be nil. It reports false once Shutdown has begun: the lock keeps new
// goroutines from slipping in between its list of sessions and its wait.
func (s *Server) start(sess *session, f func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining.Load() {
		return false
	}
	if sess != nil {
		s.sessions[sess] = struct{}{}
	}
	s.wg.Go(f)
	return true
}

func (s *Server) refuse(conn net.Conn, code, msg string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	b, err := fatal(code, msg).Encode(nil)
	if err == nil {
		_, _ = conn.Write(b)
	}
}

func (s *Server) serveSession(ctx context.Context, sess *session) {
	defer func() {
		s.mu.Lock()
		delete(s.sessions, sess)
		s.mu.Unlock()
	}()
	sess.serve(ctx)
}

// Shutdown stops accepting connections and waits until every session
// reaches an idle point between transactions. Sessions still busy when
// ctx ends are closed.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.draining.Store(true)
	for ln := range s.listeners {
		_ = ln.Close()
	}
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		sess.drainIfIdle()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		for sess := range s.sessions {
			sess.close()
		}
		s.mu.Unlock()
		<-done
		return fmt.Errorf("pgproxy: shutdown: %w", ctx.Err())
	}
}

// ActiveSessions returns the number of open client sessions.
func (s *Server) ActiveSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

func (s *Server) registerCancel(target cancelTarget) (pid uint32, secret []byte, err error) {
	var key [8]byte
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if _, err := rand.Read(key[:]); err != nil {
			return 0, nil, fmt.Errorf("backend key: %w", err)
		}
		if _, taken := s.cancels[key]; !taken {
			break
		}
	}
	s.cancels[key] = target
	return binary.BigEndian.Uint32(key[:4]), append([]byte(nil), key[4:]...), nil
}

func (s *Server) unregisterCancel(pid uint32, secret []byte) {
	key, ok := cancelKey(pid, secret)
	if !ok {
		return
	}
	s.mu.Lock()
	delete(s.cancels, key)
	s.mu.Unlock()
}

func (s *Server) cancel(ctx context.Context, pid uint32, secret []byte) {
	key, ok := cancelKey(pid, secret)
	if !ok {
		return
	}
	s.mu.Lock()
	target, found := s.cancels[key]
	s.mu.Unlock()
	if !found {
		return
	}
	if err := s.cfg.Upstream.Cancel(ctx, target.pid, target.secret); err != nil {
		s.cfg.Logger.Warn("forward cancel request", slog.Any("error", err))
	}
}

func cancelKey(pid uint32, secret []byte) ([8]byte, bool) {
	var key [8]byte
	if len(secret) != 4 {
		return key, false
	}
	binary.BigEndian.PutUint32(key[:4], pid)
	copy(key[4:], secret)
	return key, true
}
