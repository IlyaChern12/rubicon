// Command rubicon-exporter is the Rubicon journal exporter: it moves events from the
// outbox to S3-compatible storage in batches with idempotent keys.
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
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/IlyaChern12/rubicon/internal/buildinfo"
	"github.com/IlyaChern12/rubicon/internal/ops"
	"github.com/IlyaChern12/rubicon/internal/outbox"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

const name = "rubicon-exporter"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, lookup func(string) (string, bool)) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f ops.Flags
	f.Register(fs, ":9092")
	var c config
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := applyEnv(fs, lookup); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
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
	if err := c.validate(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	logger := ops.NewLogger(stderr, f.LogLevel, f.LogText).With(slog.String("service", name))
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	logger.InfoContext(ctx, "starting", slog.String("version", buildinfo.Read().String()))
	reg := ops.NewRegistry()
	metrics, err := outbox.NewMetrics(reg)
	if err != nil {
		logger.ErrorContext(ctx, "metrics", slog.Any("error", err))
		return 1
	}
	ready := &ops.Readiness{}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return ops.ListenAndServe(gctx, f.OpsAddr, ops.ServerOptions{
			Logger:          logger,
			Handler:         ops.NewHandler(reg, ready),
			Ready:           ready,
			DrainDelay:      f.DrainDelay,
			ShutdownTimeout: f.ShutdownTimeout,
		})
	})
	g.Go(func() error {
		return export(gctx, &c, f.ShutdownTimeout, logger, metrics, ready)
	})
	if err := g.Wait(); err != nil {
		logger.ErrorContext(ctx, "stopped with error", slog.Any("error", err))
		return 1
	}
	logger.InfoContext(ctx, "stopped")
	return 0
}

// export connects to PostgreSQL and S3, waiting for both, and runs the
// event and before-image loops until ctx is done.
func export(ctx context.Context, c *config, shutdown time.Duration, logger *slog.Logger, metrics *outbox.Metrics, ready *ops.Readiness) error {
	poolCfg, err := pgxpool.ParseConfig(c.pgDSN)
	if err != nil {
		return fmt.Errorf("parse -pg-dsn: %w", err)
	}
	poolCfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer pool.Close()
	store, err := s3store.New(c.s3)
	if err != nil {
		return err
	}

	loop := c.loopConfig(shutdown)
	// PostgreSQL and MinIO may come up after the exporter on the stand, so
	// wait for them instead of exiting.
	err = outbox.Retry(ctx, "connect", logger, loop, func(ctx context.Context) error {
		if err := pool.Ping(ctx); err != nil {
			return fmt.Errorf("ping postgres: %w", err)
		}
		return store.Init(ctx)
	})
	if err != nil {
		return nil //nolint:nilerr // only shutdown ends Retry with an error
	}
	logger.InfoContext(ctx, "connected", slog.String("bucket", c.s3.Bucket), slog.String("conditional", string(store.Mode())))
	ready.Set(true)

	st := outbox.InstrumentStore(store, metrics)
	exp, err := outbox.NewExporter(outbox.NewPGQueue(pool), st, c.outbox, logger, metrics)
	if err != nil {
		return err
	}
	images := snapshot.NewExporter(pool, st, snapshot.Config{Prefix: c.outbox.BeforeImagePrefix, BatchSize: c.imageBatch})

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return exp.Run(gctx, outbox.RunConfig{Loop: loop, RecoverInterval: c.recoverInterval, LagInterval: c.lagInterval})
	})
	g.Go(func() error {
		return outbox.RunLoop(gctx, "before-images", logger, loop, func(ctx context.Context) (int, error) {
			n, err := images.ExportOnce(ctx)
			metrics.ExportedImages(n)
			return n, err
		})
	})
	return g.Wait()
}
