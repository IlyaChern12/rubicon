// Command rubicon-control is the Rubicon control plane: Admin API, configuration versions,
// trigger generation, lease computation and fence_state compaction.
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
	"github.com/IlyaChern12/rubicon/internal/ops"
)

const name = "rubicon-control"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f ops.Flags
	f.Register(fs, ":9091")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := f.Validate(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	switch {
	case f.Version:
		_, _ = fmt.Fprintln(stdout, name, buildinfo.Read())
		return 0
	case f.Healthcheck:
		return ops.RunProbe(ctx, f.OpsAddr, stderr)
	}

	logger := ops.NewLogger(stderr, f.LogLevel, f.LogText).With(slog.String("service", name))
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	logger.InfoContext(ctx, "starting", slog.String("version", buildinfo.Read().String()))
	reg := ops.NewRegistry()
	ready := &ops.Readiness{}
	ready.Set(true)
	err := ops.ListenAndServe(ctx, f.OpsAddr, ops.ServerOptions{
		Logger:          logger,
		Handler:         ops.NewHandler(reg, ready),
		Ready:           ready,
		DrainDelay:      f.DrainDelay,
		ShutdownTimeout: f.ShutdownTimeout,
	})
	if err != nil {
		logger.ErrorContext(ctx, "stopped with error", slog.Any("error", err))
		return 1
	}
	logger.InfoContext(ctx, "stopped")
	return 0
}
