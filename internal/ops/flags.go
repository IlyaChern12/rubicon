package ops

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// Flags are the command-line flags shared by rubicon-control and
// rubicon-exporter.
type Flags struct {
	OpsAddr         string
	LogLevel        slog.Level
	LogText         bool
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
	Healthcheck     bool
	Version         bool
}

// Register adds the flags to fs.
func (f *Flags) Register(fs *flag.FlagSet, defaultOpsAddr string) {
	fs.StringVar(&f.OpsAddr, "ops-addr", defaultOpsAddr, "address of the /healthz, /readyz and /metrics endpoint")
	fs.TextVar(&f.LogLevel, "log-level", slog.LevelInfo, "log level: debug, info, warn or error")
	fs.BoolVar(&f.LogText, "log-text", false, "write text logs instead of JSON")
	fs.DurationVar(&f.DrainDelay, "drain-delay", 0, "time to keep serving with /readyz failing before shutdown")
	fs.DurationVar(&f.ShutdownTimeout, "shutdown-timeout", 30*time.Second, "graceful shutdown timeout")
	f.RegisterProbe(fs)
}

// Validate rejects durations that would break graceful shutdown.
func (f *Flags) Validate() error {
	if f.ShutdownTimeout <= 0 {
		return fmt.Errorf("-shutdown-timeout must be positive, got %s", f.ShutdownTimeout)
	}
	if f.DrainDelay < 0 {
		return fmt.Errorf("-drain-delay must not be negative, got %s", f.DrainDelay)
	}
	return nil
}

// RegisterProbe adds only --healthcheck and --version.
func (f *Flags) RegisterProbe(fs *flag.FlagSet) {
	fs.BoolVar(&f.Healthcheck, "healthcheck", false, "probe /healthz of the instance on --ops-addr and exit")
	fs.BoolVar(&f.Version, "version", false, "print version and exit")
}

// RunProbe probes the instance listening on addr and returns the exit code.
func RunProbe(ctx context.Context, addr string, stderr io.Writer) int {
	url, err := HealthURL(addr)
	if err == nil {
		err = Probe(ctx, url, 3*time.Second)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
