package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/IlyaChern12/rubicon/internal/pgproxy"
)

// readyLogEvery spaces out the "still waiting" log lines while the storages
// are unavailable at start.
const readyLogEvery = 5 * time.Second

// Run serves until ctx is canceled, then drains. The ops endpoint comes up
// first; the RESP and PostgreSQL listeners open only once Redis, the
// generation and PgBouncer are available, so a service never reaches a
// gateway that cannot fence its writes. ops is the already bound ops
// listener; Run closes it.
func (g *Gateway) Run(ctx context.Context, ops net.Listener) error {
	defer g.close()

	bg, stopBG := context.WithCancel(context.WithoutCancel(ctx))
	// The writers flush what is left after the sessions are gone and before
	// close takes the pool away.
	var writers sync.WaitGroup
	defer func() {
		stopBG()
		writers.Wait()
	}()
	if g.outbox != nil {
		writers.Go(func() { _ = g.outbox.Run(bg) })
	}
	if g.holds != nil {
		writers.Go(func() { g.holds.Run(bg) })
	}
	opsDone := make(chan error, 1)
	opsSrv := &http.Server{
		Handler:           g.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(g.log.Handler(), slog.LevelWarn),
	}
	go func() { opsDone <- opsSrv.Serve(ops) }()
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = opsSrv.Shutdown(sctx)
	}()

	go g.watcher.Run(bg)
	go g.cache.Run(bg, time.Second)
	go g.releases.Run(bg, g.rdb)
	go g.refreshLoop(bg)

	if err := g.waitReady(ctx); err != nil {
		g.log.InfoContext(ctx, "stopped before the storages became available")
		return nil
	}

	var lc net.ListenConfig
	redisLn, err := lc.Listen(ctx, "tcp", g.cfg.Listeners.Redis.Addr)
	if err != nil {
		return fmt.Errorf("listen redis %s: %w", g.cfg.Listeners.Redis.Addr, err)
	}
	pgLn, err := lc.Listen(ctx, "tcp", g.cfg.Listeners.Postgres.Addr)
	if err != nil {
		_ = redisLn.Close()
		return fmt.Errorf("listen postgres %s: %w", g.cfg.Listeners.Postgres.Addr, err)
	}
	g.mu.Lock()
	g.redisAddr, g.pgAddr = redisLn.Addr(), pgLn.Addr()
	g.mu.Unlock()

	// Redis sessions get their own context: they are cut only after the
	// PostgreSQL sessions have drained, so a transaction in flight can still
	// run its pre-commit check against Redis.
	redisCtx, stopRedis := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRedis()
	errc := make(chan error, 2)
	g.listening.Store(2)
	go func() {
		err := g.redisSrv.Serve(redisCtx, redisLn)
		g.listening.Add(-1)
		errc <- wrapServe("redis", err)
	}()
	go func() {
		err := g.pgSrv.Serve(context.WithoutCancel(ctx), pgLn)
		g.listening.Add(-1)
		if errors.Is(err, pgproxy.ErrServerClosed) {
			err = nil
		}
		errc <- wrapServe("postgres", err)
	}()
	g.ready.Store(true)
	g.log.InfoContext(ctx, "listening",
		slog.String("redis", redisLn.Addr().String()),
		slog.String("postgres", pgLn.Addr().String()),
		slog.Int64("generation", g.health.Generation()))

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errc:
		// A listener died: report it and shut the other one down too.
		runErr = err
	case err := <-opsDone:
		runErr = fmt.Errorf("ops server: %w", err)
	}
	g.shutdown(ctx, stopRedis)
	return runErr
}

func wrapServe(name string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s listener: %w", name, err)
}

// shutdown fails /readyz, waits DrainDelay, lets PostgreSQL sessions reach
// the end of their transactions within ShutdownTimeout and then closes the
// Redis sessions.
func (g *Gateway) shutdown(ctx context.Context, stopRedis context.CancelFunc) {
	g.draining.Store(true)
	g.log.InfoContext(ctx, "draining",
		slog.Duration("drain_delay", g.set.DrainDelay),
		slog.Int("postgres_sessions", g.pgSrv.ActiveSessions()),
		slog.Int("redis_sessions", g.redisSrv.Sessions()))
	if g.set.DrainDelay > 0 {
		time.Sleep(g.set.DrainDelay)
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.cfg.Limits.ShutdownTimeout)
	defer cancel()
	if err := g.pgSrv.Shutdown(sctx); err != nil {
		g.log.WarnContext(ctx, "postgres sessions closed forcibly", slog.Any("error", err))
	}
	stopRedis()
}

// waitReady blocks until Health.Ready or ctx is done.
func (g *Gateway) waitReady(ctx context.Context) error {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	lastLog := time.Now()
	for !g.health.Ready() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		if time.Since(lastLog) >= readyLogEvery {
			lastLog = time.Now()
			g.log.WarnContext(ctx, "waiting for storages",
				slog.Bool("redis", g.health.RedisAvailable()),
				slog.Int64("generation", g.health.Generation()),
				slog.Bool("postgres", g.health.PostgresAvailable()))
		}
	}
	return nil
}

// refreshLoop reads the protected tables and TTL recommendations and keeps
// the PostgreSQL availability flag. The first round runs at once.
func (g *Gateway) refreshLoop(ctx context.Context) {
	policyT := time.NewTicker(g.set.PolicyRefresh)
	defer policyT.Stop()
	ttlT := time.NewTicker(g.set.TTLRefresh)
	defer ttlT.Stop()
	g.refreshPolicy(ctx)
	g.refreshTTL(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-policyT.C:
			g.refreshPolicy(ctx)
		case <-ttlT.C:
			g.refreshTTL(ctx)
		}
		g.health.Refresh()
	}
}

func (g *Gateway) refreshPolicy(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, g.cfg.Upstream.Postgres.DialTimeout+time.Second)
	defer cancel()
	changed, err := g.policy.Refresh(ctx)
	g.health.SetPostgresAvailable(err == nil)
	if err != nil {
		if ctx.Err() == nil || errors.Is(err, context.DeadlineExceeded) {
			g.log.Warn("refresh protected tables", slog.Any("error", err))
		}
		return
	}
	// The generation may have arrived through the watcher in the meantime.
	g.health.Refresh()
	if changed {
		if g.holds != nil {
			if err := g.holds.Patterns().SetMappings(g.policy.Mappings()); err != nil {
				g.log.Warn("hold time patterns", slog.Any("error", err))
			}
		}
		g.metrics.ConfigVersion.Set(float64(g.policy.Version()))
		g.log.Info("protected tables updated",
			slog.Int64("config_version", g.policy.Version()), slog.Int("tables", g.policy.Tables()))
	}
}

func (g *Gateway) refreshTTL(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, g.cfg.Upstream.Postgres.DialTimeout+time.Second)
	defer cancel()
	if err := g.ttl.Refresh(ctx); err != nil && ctx.Err() == nil {
		g.log.Warn("refresh ttl recommendations", slog.Any("error", err))
	}
}

func (g *Gateway) close() {
	g.recorder.Close()
	g.pool.Close()
	_ = g.rdb.Close()
	if g.sentinel != nil {
		_ = g.sentinel.Close()
	}
}

// Handler serves /healthz, /readyz and /metrics.
//
// /healthz passes while both listeners are serving; before the storages are
// first available it fails, so an orchestrator does not route a service to
// a gateway that has not opened its listeners. /readyz additionally needs
// Redis, the generation and PgBouncer, and fails during drain.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !g.Live() {
			writeStatus(w, http.StatusServiceUnavailable, "listeners not serving")
			return
		}
		writeStatus(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		switch {
		case g.draining.Load():
			writeStatus(w, http.StatusServiceUnavailable, "draining")
		case !g.health.RedisAvailable():
			writeStatus(w, http.StatusServiceUnavailable, "redis unavailable")
		case g.health.Generation() == 0:
			writeStatus(w, http.StatusServiceUnavailable, "no generation")
		case !g.health.PostgresAvailable():
			writeStatus(w, http.StatusServiceUnavailable, "pgbouncer unavailable")
		case !g.ready.Load():
			writeStatus(w, http.StatusServiceUnavailable, "starting")
		default:
			writeStatus(w, http.StatusOK, "ready")
		}
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(g.reg, promhttp.HandlerOpts{
		MaxRequestsInFlight: 4,
		Timeout:             10 * time.Second,
	}))
	return mux
}

func writeStatus(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body + "\n"))
}
