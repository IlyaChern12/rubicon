package ops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Readiness is the flag behind /readyz. The zero value is not ready.
type Readiness struct {
	ready atomic.Bool
}

// Set marks the process ready or not ready.
func (r *Readiness) Set(ready bool) {
	r.ready.Store(ready)
}

// Ready reports the current state.
func (r *Readiness) Ready() bool {
	return r.ready.Load()
}

// NewRegistry returns a registry with the Go runtime and process collectors.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return reg
}

// NewHandler serves /healthz (process is alive), /readyz (process accepts
// traffic) and /metrics.
func NewHandler(g prometheus.Gatherer, ready *Readiness) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Ready() {
			writeStatus(w, http.StatusServiceUnavailable, "not ready")
			return
		}
		writeStatus(w, http.StatusOK, "ready")
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(g, promhttp.HandlerOpts{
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

// ServerOptions configure Serve.
type ServerOptions struct {
	Logger  *slog.Logger
	Handler http.Handler
	// Ready is set by the caller once its dependencies are available and
	// cleared by Serve when shutdown starts.
	Ready *Readiness
	// DrainDelay keeps serving with /readyz failing before shutdown starts,
	// so load balancers stop sending new connections first.
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
}

// ListenAndServe listens on addr and calls Serve.
func ListenAndServe(ctx context.Context, addr string, opts ServerOptions) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen ops %s: %w", addr, err)
	}
	return Serve(ctx, ln, opts)
}

// Serve serves the ops handler on ln until ctx is canceled, then marks the
// process not ready, waits DrainDelay and shuts the server down gracefully.
// Connections still open after ShutdownTimeout are closed forcibly.
func Serve(ctx context.Context, ln net.Listener, opts ServerOptions) error {
	srv := &http.Server{
		Handler:           opts.Handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		ErrorLog:          slog.NewLogLogger(opts.Logger.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() {
		errc <- srv.Serve(ln)
	}()
	opts.Logger.InfoContext(ctx, "ops server started", slog.String("addr", ln.Addr().String()))

	select {
	case err := <-errc:
		opts.Ready.Set(false)
		return fmt.Errorf("ops server: %w", err)
	case <-ctx.Done():
	}

	opts.Ready.Set(false)
	opts.Logger.InfoContext(ctx, "shutting down", slog.Duration("drain_delay", opts.DrainDelay))
	if opts.DrainDelay > 0 {
		time.Sleep(opts.DrainDelay)
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opts.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		return fmt.Errorf("ops server shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("ops server: %w", err)
	}
	return nil
}
