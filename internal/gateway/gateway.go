package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/clientid"
	"github.com/IlyaChern12/rubicon/internal/config"
	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/generation"
	"github.com/IlyaChern12/rubicon/internal/journal"
	"github.com/IlyaChern12/rubicon/internal/outbox"
	"github.com/IlyaChern12/rubicon/internal/pgproxy"
	"github.com/IlyaChern12/rubicon/internal/redisproxy"
	"github.com/IlyaChern12/rubicon/internal/telemetry"
)

// Options are the collaborators of a Gateway that do not come from the
// configuration.
type Options struct {
	Logger   *slog.Logger
	Registry *prometheus.Registry
	// Journal receives the events of both proxies and the generation
	// tracker. Nil logs them with slog.
	Journal journal.Sink
	// Hold receives lock hold times. Nil drops them, unless Persist is set.
	Hold redisproxy.HoldObserver
	// Persist additionally writes journal events to fence.outbox_event and,
	// when Hold is nil, hold times to fence.hold_histogram.
	Persist bool
	// Version is reported in the startup log.
	Version string
}

// Gateway is one gateway process: the RESP and PostgreSQL listeners and
// what they share.
type Gateway struct {
	cfg  config.Config
	set  Settings
	log  *slog.Logger
	reg  *prometheus.Registry
	sink journal.Sink

	metrics  *contracts.Metrics
	pool     *pgxpool.Pool
	rdb      redis.UniversalClient
	sentinel *redis.SentinelClient
	tracker  *generation.Tracker
	watcher  *generation.Watcher
	cache    *redisproxy.MemoryCache
	releases *redisproxy.ReleaseLog // nil when turned off
	health   *Health
	policy   *Policy
	ttl      *TTLCache
	recorder *pgproxy.ViolationRecorder
	outbox   *outbox.Sink              // nil unless Options.Persist
	holds    *telemetry.HoldAggregator // nil unless Options.Persist
	redisSrv *redisproxy.Server
	pgSrv    *pgproxy.Server

	ready     atomic.Bool
	listening atomic.Int32
	draining  atomic.Bool

	mu        sync.Mutex
	redisAddr net.Addr
	pgAddr    net.Addr
}

// New builds a gateway from a validated configuration. It opens no
// connections: pools connect lazily, Run waits for the storages.
func New(ctx context.Context, cfg config.Config, set Settings, opts Options) (*Gateway, error) {
	g := &Gateway{cfg: cfg, set: set, log: opts.Logger, reg: opts.Registry, sink: opts.Journal}
	if g.log == nil {
		g.log = slog.New(slog.DiscardHandler)
	}
	if g.reg == nil {
		g.reg = prometheus.NewRegistry()
	}
	if g.sink == nil {
		g.sink = journal.NewSlogSink(g.log.With(slog.String("component", "journal")))
	}
	m, err := contracts.NewMetrics(g.reg)
	if err != nil {
		return nil, fmt.Errorf("gateway: metrics: %w", err)
	}
	g.metrics = m

	if g.pool, err = newServicePool(ctx, cfg); err != nil {
		return nil, err
	}
	hold := opts.Hold
	if opts.Persist {
		if hold, err = g.persist(hold); err != nil {
			g.pool.Close()
			return nil, err
		}
	}
	if hold == nil {
		hold = NoHold{}
	}
	g.rdb, g.sentinel = newRedisClients(cfg, set)

	g.tracker = generation.NewTracker(generation.NewPGStore(g.pool), generation.TrackerOptions{
		GatewayID: cfg.GatewayID,
		Journal:   g.sink,
		Metrics:   m,
		Logger:    g.log.With(slog.String("component", "generation")),
	})
	g.health = NewHealth(g.tracker, m.FailClosed, g.log.With(slog.String("component", "health")))
	g.cache = redisproxy.NewMemoryCache(nil, redisproxy.HoldOnExpire(hold))
	// Locks taken on the previous master may be lost; their epochs must not
	// reach fence.enter (sidecar) or serve as hints (pool) any longer.
	g.tracker.OnChange(func(generation.State) { g.cache.Clear() })
	g.releases, err = redisproxy.NewReleaseLog(set.ReleaseReplay, g.tracker, g.log, g.reg)
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	g.tracker.OnChange(func(generation.State) { g.releases.Notify() })
	g.watcher = &generation.Watcher{
		Master:   g.rdb,
		Sentinel: g.sentinel,
		Tracker:  g.tracker,
		Interval: cfg.Upstream.Redis.GenerationPollInterval,
		Health:   g.health,
		Logger:   g.log.With(slog.String("component", "watcher")),
	}
	g.policy = NewPolicy(g.pool)
	g.ttl = NewTTLCache(g.pool)
	g.recorder = pgproxy.NewViolationRecorder(pgproxy.RecorderOptions{
		Store:   ViolationStore{DB: g.pool},
		Sink:    g.sink,
		Metrics: m,
		Logger:  g.log.With(slog.String("component", "violations")),
	})

	ids, err := clientid.New(clientid.Options{
		Mode:           clientid.Mode(cfg.ClientIdentity.Mode),
		ID:             cfg.ClientIdentity.ClientID,
		TrustedProxies: cfg.ClientIdentity.TrustedProxies,
		HeaderTimeout:  cfg.Limits.HandshakeTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}

	g.redisSrv, err = redisproxy.New(redisproxy.Config{
		GatewayID:       cfg.GatewayID,
		ClientAuth:      redisproxy.Credentials{Username: set.RedisClientUsername, Password: set.RedisClientPassword.Value()},
		UpstreamAuth:    redisproxy.Credentials{Username: cfg.Upstream.Redis.Username, Password: cfg.Upstream.Redis.Password.Value()},
		MaxConnections:  cfg.Limits.MaxConnections,
		MaxMessageBytes: cfg.Limits.MaxMessageBytes,
		MaxPipeline:     cfg.Limits.MaxPipeline,
		IdleTimeout:     cfg.Limits.IdleTimeout,
		UpstreamTimeout: cfg.Limits.UpstreamTimeout,
		MaxTTL:          cfg.Defaults.TTL.MaxTTL,
	}, redisproxy.Deps{
		Dialer:      newDialer(cfg, set),
		Generations: g.tracker,
		Identify:    ids.Identify,
		Cache:       g.cache,
		TTL:         g.ttl,
		Journal:     g.sink,
		Metrics:     m,
		Health:      g.health,
		Hold:        hold,
		Releases:    g.releases,
		Logger:      g.log,
	})
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}

	holders := RedisHolders{Client: g.rdb}
	var epochs pgproxy.EpochSource = CacheEpochs{Cache: g.cache}
	if ids.Mode() == clientid.ModeProxyProtocol {
		// Behind the pool another replica may have served the acquire, so
		// the local cache can hold an older epoch of this client.
		epochs = pgproxy.HolderEpochSource{Hints: CacheHints{Cache: g.cache}, Holders: holders}
	}
	upstreamTLS, err := tlsConfig(cfg.Upstream.Postgres)
	if err != nil {
		return nil, err
	}
	g.pgSrv, err = pgproxy.New(pgproxy.Config{
		GatewayID: cfg.GatewayID,
		ViaSecret: set.ViaSecret,
		Auth:      set.ClientAuth,
		Upstream: &pgproxy.PGConnector{
			Addr:        cfg.Upstream.Postgres.Addr,
			Credentials: set.Backend,
			TLS:         upstreamTLS,
			DialTimeout: cfg.Upstream.Postgres.DialTimeout,
		},
		ClientID:           ids,
		ProxyProtocol:      ids.ProxyProtocol(),
		Epochs:             epochs,
		Locks:              pgproxy.HolderLockChecker{Holders: holders},
		Health:             g.health,
		Tables:             g.policy,
		DefaultMode:        cfg.Defaults.Mode,
		PrecommitMinTTL:    cfg.Limits.PrecommitDeadline,
		LockServiceTimeout: lockServiceTimeout(cfg),
		Violations:         g.recorder,
		Journal:            g.sink,
		Metrics:            m,
		Logger:             g.log,
		MaxConnections:     cfg.Limits.MaxConnections,
		MaxMessageBytes:    cfg.Limits.MaxMessageBytes,
		HandshakeTimeout:   cfg.Limits.HandshakeTimeout,
		IdleTimeout:        cfg.Limits.IdleTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	return g, nil
}

// persist adds the PostgreSQL destinations of journal events and hold times.
// Both are off the path of correctness and write through the service pool.
func (g *Gateway) persist(hold redisproxy.HoldObserver) (redisproxy.HoldObserver, error) {
	var err error
	g.outbox, err = outbox.NewSink(g.pool, outbox.SinkConfig{}, g.log.With(slog.String("component", "outbox")), g.reg)
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	g.sink = journal.Multi{g.sink, g.outbox}
	if hold != nil {
		return hold, nil
	}
	g.holds, err = telemetry.NewHoldAggregator(
		telemetry.AggregatorConfig{GatewayID: g.cfg.GatewayID},
		telemetry.AggregatorDeps{Store: g.pool, Metric: g.metrics.LockHold, Logger: g.log})
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	return g.holds, nil
}

// lockServiceTimeout bounds the Redis round trips made inside a PostgreSQL
// transaction (holder reads, the pre-commit check). They run on a pooled
// connection to the master, so the upstream timeout is far too generous.
func lockServiceTimeout(cfg config.Config) time.Duration {
	return min(max(cfg.Upstream.Redis.DialTimeout, 100*time.Millisecond), time.Second)
}

func newServicePool(ctx context.Context, cfg config.Config) (*pgxpool.Pool, error) {
	pg := cfg.Upstream.Postgres
	host, port, err := net.SplitHostPort(pg.Addr)
	if err != nil {
		return nil, fmt.Errorf("gateway: upstream.postgres.addr: %w", err)
	}
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(pg.ServiceUser, pg.ServicePassword.Value()),
		Host:   net.JoinHostPort(host, port),
		Path:   "/" + pg.Database,
	}
	q := url.Values{}
	q.Set("sslmode", pg.TLSMode)
	q.Set("application_name", "rubicon-"+cfg.GatewayID)
	q.Set("pool_max_conns", "4")
	q.Set("pool_min_conns", "0")
	u.RawQuery = q.Encode()
	pc, err := pgxpool.ParseConfig(u.String())
	if err != nil {
		// The URL holds the service password; do not echo it.
		return nil, errors.New("gateway: invalid service connection settings")
	}
	pc.ConnConfig.ConnectTimeout = pg.DialTimeout
	// PgBouncer runs in transaction mode: no named prepared statements that
	// would outlive the transaction on a different server connection.
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("gateway: service pool: %w", err)
	}
	return pool, nil
}

func newRedisClients(cfg config.Config, set Settings) (redis.UniversalClient, *redis.SentinelClient) {
	r := cfg.Upstream.Redis
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: r.DialTimeout, KeepAlive: 30 * time.Second}
		return d.DialContext(ctx, network, set.mapAddr(addr))
	}
	if r.Mode == config.RedisModeDirect {
		return redis.NewClient(&redis.Options{
			Addr:         r.Addrs[0],
			Username:     r.Username,
			Password:     r.Password.Value(),
			DialTimeout:  r.DialTimeout,
			ReadTimeout:  r.DialTimeout,
			WriteTimeout: r.DialTimeout,
			PoolSize:     8,
			MaxRetries:   -1,
			Dialer:       dial,
		}), nil
	}
	master := redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName:       r.MasterName,
		SentinelAddrs:    r.Addrs,
		SentinelPassword: r.SentinelPassword.Value(),
		Username:         r.Username,
		Password:         r.Password.Value(),
		DialTimeout:      r.DialTimeout,
		ReadTimeout:      r.DialTimeout,
		WriteTimeout:     r.DialTimeout,
		PoolSize:         8,
		MaxRetries:       -1,
		Dialer:           dial,
	})
	sentinel := redis.NewSentinelClient(&redis.Options{
		Addr:        r.Addrs[0],
		Password:    r.SentinelPassword.Value(),
		DialTimeout: r.DialTimeout,
		MaxRetries:  -1,
	})
	return master, sentinel
}

func newDialer(cfg config.Config, set Settings) redisproxy.Dialer {
	r := cfg.Upstream.Redis
	if r.Mode == config.RedisModeDirect {
		return redisproxy.NetDialer{Addr: set.mapAddr(r.Addrs[0]), Timeout: r.DialTimeout}
	}
	return &redisproxy.SentinelDialer{
		Sentinels:  r.Addrs,
		MasterName: r.MasterName,
		Password:   r.SentinelPassword.Value(),
		Timeout:    r.DialTimeout,
		AddrMap:    set.mapAddr,
	}
}

func tlsConfig(pg config.PostgresUpstream) (*tls.Config, error) {
	host, _, err := net.SplitHostPort(pg.Addr)
	if err != nil {
		return nil, fmt.Errorf("gateway: upstream.postgres.addr: %w", err)
	}
	switch pg.TLSMode {
	case "", "disable":
		return nil, nil
	case "require":
		// libpq semantics: encrypt, but do not check the certificate.
		return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, nil //nolint:gosec // sslmode=require
	case "verify-ca", "verify-full":
		// verify-ca is served as verify-full: Go checks the host name
		// together with the chain, and PgBouncer has a proper name here.
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}, nil
	default:
		return nil, fmt.Errorf("gateway: unknown tls_mode %q", pg.TLSMode)
	}
}

// Health returns the shared health state.
func (g *Gateway) Health() *Health { return g.health }

// Addrs returns the addresses the RESP and PostgreSQL listeners are bound
// to, nil until they are.
func (g *Gateway) Addrs() (redisAddr, pgAddr net.Addr) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.redisAddr, g.pgAddr
}

// Ready reports whether /readyz passes.
func (g *Gateway) Ready() bool {
	return g.ready.Load() && !g.draining.Load() && g.health.Ready()
}

// Live reports whether /healthz passes: both listeners are serving.
func (g *Gateway) Live() bool {
	return g.listening.Load() == 2
}
