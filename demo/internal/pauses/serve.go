package pauses

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// EnvAddr turns the telemetry on: the address /metrics is served on, for
// example ":9101". Unset or empty, nothing is installed.
const EnvAddr = "PAUSES_METRICS_ADDR"

// NewRegistry returns a registry with the tap metrics, the process
// collector and, for Go processes, the runtime collector including the GC
// stop-the-world histogram go_sched_pauses_total_gc_seconds.
func NewRegistry(goRuntime bool) (*prometheus.Registry, *Metrics) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if goRuntime {
		reg.MustRegister(collectors.NewGoCollector(collectors.WithGoCollectorRuntimeMetrics(
			collectors.MetricsGC, collectors.MetricsScheduler)))
	}
	return reg, NewMetrics(reg)
}

// Listen opens the metrics listener. It is separate from Serve so that a
// bad address fails at startup rather than in a goroutine.
func Listen(ctx context.Context, addr string) (net.Listener, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("pauses: listen %s: %w", addr, err)
	}
	return ln, nil
}

// Serve answers GET /metrics on ln until ctx is done.
func Serve(ctx context.Context, ln net.Listener, reg *prometheus.Registry) error {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("pauses: serve metrics: %w", err)
	}
	return nil
}

// InstallFromEnv is called from the init function of a Go demo service.
// With EnvAddr set it replaces os.Stderr, where the service writes its JSON
// log, with a pipe that is copied back to the original stderr and parsed
// on the way, and serves the metrics. It must run before the service
// captures os.Stderr, which init guarantees.
func InstallFromEnv() {
	addr := os.Getenv(EnvAddr)
	if addr == "" {
		return
	}
	if err := install(context.Background(), addr); err != nil {
		// The service still works without telemetry; say why it is missing.
		fmt.Fprintln(os.Stderr, "pause telemetry disabled:", err)
	}
}

func install(ctx context.Context, addr string) error {
	ln, err := Listen(ctx, addr)
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("pauses: pipe: %w", err)
	}
	reg, m := NewRegistry(true)
	orig := os.Stderr
	os.Stderr = w
	go func() {
		if err := Copy(orig, r, m); err != nil {
			// stderr itself is broken; drain the pipe so the service never
			// blocks on a log write.
			_, _ = io.Copy(io.Discard, r)
		}
	}()
	go func() {
		if err := Serve(ctx, ln, reg); err != nil {
			fmt.Fprintln(orig, err)
		}
	}()
	return nil
}
