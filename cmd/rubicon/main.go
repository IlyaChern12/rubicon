// Command rubicon is the Rubicon gateway: the data plane that proxies RESP
// and the PostgreSQL protocol between services and the storages.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/IlyaChern12/rubicon/internal/buildinfo"
	"github.com/IlyaChern12/rubicon/internal/config"
	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/ops"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, lookup config.LookupEnv) int {
	fs := flag.NewFlagSet("rubicon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to rubicon.yaml (default $"+config.EnvConfigPath+")")
	defaultOps := config.Default().Listeners.Ops.Addr
	if v, ok := lookup("RUBICON_LISTENERS_OPS_ADDR"); ok {
		defaultOps = v
	}
	opsAddr := fs.String("ops-addr", defaultOps, "ops address probed by --healthcheck")
	var f ops.Flags
	f.RegisterProbe(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	switch {
	case f.Version:
		_, _ = fmt.Fprintln(stdout, "rubicon", buildinfo.Read())
		return 0
	case f.Healthcheck:
		return ops.RunProbe(ctx, *opsAddr, stderr)
	}

	path := *configPath
	if path == "" {
		path, _ = lookup(config.EnvConfigPath)
	}
	cfg, err := config.Load(path, lookup)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	logger := ops.NewLogger(stderr, cfg.Telemetry.LogLevel, cfg.Telemetry.LogFormat == config.LogText).
		With(slog.String("service", "rubicon"), slog.String("gateway_id", cfg.GatewayID))

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	reg := ops.NewRegistry()
	if _, err := contracts.NewMetrics(reg); err != nil {
		logger.ErrorContext(ctx, "metrics", slog.Any("error", err))
		return 1
	}
	logger.InfoContext(ctx, "starting",
		slog.String("version", buildinfo.Read().String()),
		slog.String("identity_mode", string(cfg.ClientIdentity.Mode)),
		slog.String("default_mode", string(cfg.Defaults.Mode)),
	)

	// Until the proxies exist there is nothing to wait for; the gateway will
	// report ready only after the Redis master and its generation are known.
	ready := &ops.Readiness{}
	ready.Set(true)
	err = ops.ListenAndServe(ctx, cfg.Listeners.Ops.Addr, ops.ServerOptions{
		Logger:          logger,
		Handler:         ops.NewHandler(reg, ready),
		Ready:           ready,
		ShutdownTimeout: cfg.Limits.ShutdownTimeout,
	})
	if err != nil {
		logger.ErrorContext(ctx, "stopped with error", slog.Any("error", err))
		return 1
	}
	logger.InfoContext(ctx, "stopped")
	return 0
}
