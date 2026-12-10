package main

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/IlyaChern12/rubicon/internal/outbox"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

// config holds the exporter flags. Every flag can also be set through the
// environment as RUBICON_<FLAG> with dashes turned into underscores, e.g.
// RUBICON_PG_DSN; the command line wins.
type config struct {
	pgDSN           string
	s3              s3store.Config
	conditional     string
	outbox          outbox.Config
	imageBatch      int
	pollInterval    time.Duration
	recoverInterval time.Duration
	lagInterval     time.Duration
	maxBackoff      time.Duration
	eventsPerSecond float64
}

func (c *config) register(fs *flag.FlagSet) {
	fs.StringVar(&c.pgDSN, "pg-dsn", "", "PostgreSQL connection string of the rubicon_exporter role")
	fs.StringVar(&c.s3.Endpoint, "s3-endpoint", "", "S3 endpoint as host:port")
	fs.StringVar(&c.s3.Bucket, "s3-bucket", "rubicon-audit", "bucket of the journal")
	fs.StringVar(&c.s3.AccessKey, "s3-access-key", "", "S3 access key (prefer RUBICON_S3_ACCESS_KEY)")
	fs.StringVar(&c.s3.SecretKey, "s3-secret-key", "", "S3 secret key (prefer RUBICON_S3_SECRET_KEY)")
	fs.StringVar(&c.s3.Region, "s3-region", "", "S3 region")
	fs.BoolVar(&c.s3.Secure, "s3-secure", false, "use HTTPS for S3")
	fs.StringVar(&c.conditional, "s3-conditional", string(s3store.ConditionalAuto),
		"how existing objects are kept: auto, header (If-None-Match) or stat (HEAD before PUT)")
	fs.StringVar(&c.outbox.Prefix, "events-prefix", outbox.DefaultPrefix, "key prefix of event batches")
	fs.StringVar(&c.outbox.BeforeImagePrefix, "before-image-prefix", snapshot.DefaultPrefix, "key prefix of before-images")
	fs.IntVar(&c.outbox.BatchSize, "batch-size", outbox.DefaultBatchSize, "most events in one object")
	fs.IntVar(&c.imageBatch, "image-batch-size", snapshot.DefaultBatchSize, "before-images taken per transaction")
	fs.DurationVar(&c.pollInterval, "poll-interval", time.Second, "pause after finding the outbox empty")
	fs.DurationVar(&c.recoverInterval, "recover-interval", 30*time.Second, "how often abandoned batches are finished")
	fs.DurationVar(&c.lagInterval, "lag-interval", 5*time.Second, "how often rubicon_outbox_lag_seconds is refreshed")
	fs.DurationVar(&c.maxBackoff, "max-backoff", 30*time.Second, "longest pause between retries after errors")
	fs.Float64Var(&c.eventsPerSecond, "max-events-per-second", 0, "export rate limit, 0 for none")
}

func (c *config) validate() error {
	var errs []error
	if c.pgDSN == "" {
		errs = append(errs, errors.New("-pg-dsn is required"))
	}
	if c.s3.Endpoint == "" {
		errs = append(errs, errors.New("-s3-endpoint is required"))
	}
	c.s3.Conditional = s3store.Conditional(c.conditional)
	if _, err := s3store.New(c.s3); err != nil && c.s3.Endpoint != "" {
		errs = append(errs, err)
	}
	if c.outbox.BatchSize < 1 || c.outbox.BatchSize > outbox.MaxBatchSize {
		errs = append(errs, fmt.Errorf("-batch-size must be in 1..%d", outbox.MaxBatchSize))
	}
	if c.imageBatch < 1 || c.imageBatch > outbox.MaxBatchSize {
		errs = append(errs, fmt.Errorf("-image-batch-size must be in 1..%d", outbox.MaxBatchSize))
	}
	for name, d := range map[string]time.Duration{
		"-poll-interval": c.pollInterval, "-recover-interval": c.recoverInterval,
		"-lag-interval": c.lagInterval, "-max-backoff": c.maxBackoff,
	} {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", name))
		}
	}
	if c.eventsPerSecond < 0 {
		errs = append(errs, errors.New("-max-events-per-second must not be negative"))
	}
	return errors.Join(errs...)
}

func (c *config) loopConfig(shutdown time.Duration) outbox.LoopConfig {
	cfg := outbox.LoopConfig{
		PollInterval: c.pollInterval,
		MaxBackoff:   c.maxBackoff,
		StepTimeout:  shutdown,
	}
	if c.eventsPerSecond > 0 {
		cfg.Limiter = rate.NewLimiter(rate.Limit(c.eventsPerSecond), max(c.outbox.BatchSize, c.imageBatch))
	}
	return cfg
}

// applyEnv fills flags not given on the command line from RUBICON_*.
func applyEnv(fs *flag.FlagSet, lookup func(string) (string, bool)) error {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		if set[f.Name] {
			return
		}
		env := "RUBICON_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := lookup(env); ok && v != "" {
			if err := fs.Set(f.Name, v); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", env, err))
			}
		}
	})
	return errors.Join(errs...)
}
