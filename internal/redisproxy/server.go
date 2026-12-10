package redisproxy

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/journal"
	"github.com/IlyaChern12/rubicon/internal/lockproto"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

// Credentials are a Redis ACL user and password.
type Credentials struct {
	Username string
	Password string
}

// Config holds the limits and credentials of the proxy.
type Config struct {
	// GatewayID goes into journal events.
	GatewayID string
	// ClientAuth are the credentials clients present to the gateway. With
	// an empty password clients are not asked to authenticate.
	ClientAuth Credentials
	// UpstreamAuth are the credentials of the rubicon_gateway ACL user the
	// gateway uses towards Redis; services never see them.
	UpstreamAuth Credentials

	MaxConnections int
	// MaxMessageBytes bounds a single bulk string from either side.
	MaxMessageBytes int
	// MaxPipeline bounds the commands of one session waiting for replies.
	MaxPipeline int
	// IdleTimeout closes sessions without commands; zero disables it.
	IdleTimeout time.Duration
	// UpstreamTimeout bounds the connection handshake and the internal
	// round trips the gateway makes on a session (master check, acquire).
	UpstreamTimeout time.Duration
	// MaxTTL caps the lease a TTLSource recommendation can raise a lock to.
	// It never lowers what the client asked for.
	MaxTTL time.Duration
}

func (c Config) withDefaults() Config {
	if c.GatewayID == "" {
		c.GatewayID = "rubicon"
	}
	if c.MaxConnections <= 0 {
		c.MaxConnections = 10000
	}
	if c.MaxPipeline <= 0 {
		c.MaxPipeline = 1024
	}
	if c.UpstreamTimeout <= 0 {
		c.UpstreamTimeout = 5 * time.Second
	}
	return c
}

// Deps are the collaborators of the proxy. Dialer and Generations are
// required; the rest may be nil.
type Deps struct {
	Dialer      Dialer
	Generations GenerationSource
	Identify    ClientIdentifier
	Recognizer  *lockproto.Recognizer
	Cache       EpochCache
	TTL         TTLSource
	Journal     journal.Sink
	Metrics     *contracts.Metrics
	Health      HealthState
	Hold        HoldObserver
	// Releases repeats lost releases after a failover.
	Releases *ReleaseLog
	Logger   *slog.Logger
	Now      func() time.Time
}

// Server accepts client connections and proxies each one to its own
// upstream connection to the Redis master.
type Server struct {
	cfg     Config
	deps    Deps
	limits  resp.Limits
	scripts scripts
	metrics *metrics
	log     *slog.Logger
	slots   chan struct{}

	mu       sync.Mutex
	sessions map[*session]struct{}
	wg       sync.WaitGroup
}

// New validates the dependencies and returns a Server.
func New(cfg Config, deps Deps) (*Server, error) {
	if deps.Dialer == nil {
		return nil, errors.New("redisproxy: Dialer is required")
	}
	if deps.Generations == nil {
		return nil, errors.New("redisproxy: Generations is required")
	}
	cfg = cfg.withDefaults()
	if deps.Identify == nil {
		deps.Identify = StaticClient("")
	}
	if deps.Recognizer == nil {
		deps.Recognizer = lockproto.NewRecognizer(0)
	}
	if deps.Journal == nil {
		deps.Journal = journal.Discard{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	lim := resp.DefaultLimits()
	if cfg.MaxMessageBytes > 0 {
		lim.MaxBulk = cfg.MaxMessageBytes
	}
	return &Server{
		cfg:      cfg,
		deps:     deps,
		limits:   lim,
		scripts:  loadScripts(),
		metrics:  newMetrics(deps.Metrics),
		log:      deps.Logger.With(slog.String("component", "redisproxy")),
		slots:    make(chan struct{}, cfg.MaxConnections),
		sessions: make(map[*session]struct{}),
	}, nil
}

// Serve accepts connections on ln until ctx is done or ln fails. On return
// every session has been closed.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	defer s.closeAll()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return fmt.Errorf("redisproxy: accept: %w", err)
		}
		select {
		case s.slots <- struct{}{}:
		default:
			// The reply Redis itself gives above maxclients.
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = conn.Write([]byte("-ERR max number of clients reached\r\n"))
			_ = conn.Close()
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { <-s.slots }()
			s.handle(ctx, conn)
		}()
	}
}

func (s *Server) handle(ctx context.Context, conn net.Conn) {
	defer func() {
		// A bug in one session must not take the gateway down.
		if r := recover(); r != nil {
			s.log.Error("session panic", slog.Any("panic", r))
			_ = conn.Close()
		}
	}()
	id, conn, err := s.deps.Identify(conn)
	if err != nil {
		s.log.Warn("client identification failed", slog.String("remote", conn.RemoteAddr().String()), slog.Any("err", err))
		_ = conn.Close()
		return
	}
	sess := newSession(s, conn, id)
	s.mu.Lock()
	s.sessions[sess] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.sessions, sess)
		s.mu.Unlock()
	}()
	sess.run(ctx)
}

func (s *Server) closeAll() {
	s.mu.Lock()
	for sess := range s.sessions {
		sess.close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// Sessions returns the number of open client sessions.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// lease returns the lease to apply: the requested one, raised to the
// recommendation of the TTL source capped by MaxTTL. It never returns less
// than requested.
func (s *Server) lease(key contracts.LockKey, requested time.Duration) time.Duration {
	if s.deps.TTL == nil {
		return requested
	}
	rec, ok := s.deps.TTL.Recommend(key)
	if !ok {
		return requested
	}
	if s.cfg.MaxTTL > 0 && rec > s.cfg.MaxTTL {
		rec = s.cfg.MaxTTL
	}
	return max(requested, rec)
}

func (s *Server) checkAuth(user, pass []byte) bool {
	want := s.cfg.ClientAuth
	if want.Password == "" {
		return true
	}
	u := want.Username
	if u == "" {
		u = "default"
	}
	if len(user) == 0 {
		user = []byte("default")
	}
	okUser := subtle.ConstantTimeCompare(user, []byte(u)) == 1
	okPass := subtle.ConstantTimeCompare(pass, []byte(want.Password)) == 1
	return okUser && okPass
}

func (s *Server) authRequired() bool { return s.cfg.ClientAuth.Password != "" }

func (s *Server) setRedisAvailable(ok bool) {
	if s.deps.Health != nil {
		s.deps.Health.SetRedisAvailable(ok)
	}
}

// emit sends a journal event. The journal must not hold up the proxy, so a
// slow or failing sink only costs a log line.
func (s *Server) emit(ctx context.Context, ev contracts.Event) {
	id, err := uuid.NewV7()
	if err == nil {
		ev.ID = id.String()
	}
	ev.TS = s.deps.Now().UTC()
	ev.GatewayID = s.cfg.GatewayID
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := s.deps.Journal.Emit(ctx, ev); err != nil {
		s.log.Debug("journal emit failed", slog.String("event_type", string(ev.Type)), slog.Any("err", err))
	}
}

func (s *Server) observeHold(key contracts.LockKey, d time.Duration) {
	if s.deps.Hold != nil && d >= 0 {
		s.deps.Hold.ObserveHold(key, d)
	}
}
