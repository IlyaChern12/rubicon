package outbox

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

// LoopConfig tunes RunLoop. Zero fields take the defaults.
type LoopConfig struct {
	// PollInterval is the pause after a step that found nothing to do.
	PollInterval time.Duration
	// MinBackoff and MaxBackoff bound the pause after a failed step; it
	// doubles with every failure in a row and is jittered.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// StepTimeout bounds one step. A step that has started is allowed to
	// finish after shutdown begins, within this time, so a batch already
	// uploaded is also marked.
	StepTimeout time.Duration
	// Limiter, if set, paces steps by the number of items they moved.
	Limiter *rate.Limiter
}

func (c LoopConfig) withDefaults() LoopConfig {
	if c.PollInterval <= 0 {
		c.PollInterval = time.Second
	}
	if c.MinBackoff <= 0 {
		c.MinBackoff = 200 * time.Millisecond
	}
	if c.MaxBackoff < c.MinBackoff {
		c.MaxBackoff = max(30*time.Second, c.MinBackoff)
	}
	if c.StepTimeout <= 0 {
		c.StepTimeout = time.Minute
	}
	return c
}

// Step does one unit of work and returns how many items it moved.
type Step func(ctx context.Context) (int, error)

// RunLoop calls step until ctx is done: right away while it keeps moving
// items, after PollInterval when it finds none and after a backoff when it
// fails. It returns nil on shutdown; step errors are logged, not returned,
// because the next attempt may well succeed.
func RunLoop(ctx context.Context, name string, logger *slog.Logger, cfg LoopConfig, step Step) error {
	cfg = cfg.withDefaults()
	failures := 0
	for ctx.Err() == nil {
		stepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.StepTimeout)
		n, err := step(stepCtx)
		cancel()
		switch {
		case err != nil:
			failures++
			d := backoff(cfg.MinBackoff, cfg.MaxBackoff, failures)
			logger.WarnContext(ctx, "step failed", slog.String("loop", name), slog.Int("failures", failures),
				slog.Duration("retry_in", d), slog.Any("error", err))
			sleep(ctx, d)
		case n == 0:
			failures = 0
			sleep(ctx, cfg.PollInterval)
		default:
			failures = 0
			if cfg.Limiter != nil {
				if err := cfg.Limiter.WaitN(ctx, min(n, cfg.Limiter.Burst())); err != nil {
					return nil
				}
			}
		}
	}
	return nil
}

// backoff returns a delay in [d/2, d) where d doubles from lo with every
// failure up to hi. The jitter keeps replicas that failed together from
// retrying in step.
func backoff(lo, hi time.Duration, failures int) time.Duration {
	d := lo
	for i := 1; i < failures && d < hi; i++ {
		d *= 2
	}
	d = min(d, hi)
	half := d / 2
	return half + rand.N(d-half+1) //nolint:gosec // jitter, not a secret
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// RunConfig is the schedule of Exporter.Run.
type RunConfig struct {
	Loop LoopConfig
	// RecoverInterval is how often abandoned batches are looked for; also
	// once at start. Default 30 s.
	RecoverInterval time.Duration
	// LagInterval is how often rubicon_outbox_lag_seconds is refreshed.
	// Default 5 s.
	LagInterval time.Duration
}

// Run exports until ctx is done. Abandoned batches are looked for at start
// and then every RecoverInterval, next to the loop that claims new ones;
// the lag metric is refreshed every LagInterval.
func (e *Exporter) Run(ctx context.Context, cfg RunConfig) error {
	if cfg.RecoverInterval <= 0 {
		cfg.RecoverInterval = 30 * time.Second
	}
	if cfg.LagInterval <= 0 {
		cfg.LagInterval = 5 * time.Second
	}
	loop := cfg.Loop.withDefaults()

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return RunLoop(ctx, "export", e.log, loop, e.ExportOnce) })
	g.Go(func() error {
		return every(ctx, cfg.RecoverInterval, func(ctx context.Context) {
			if _, err := e.Recover(ctx); err != nil {
				e.log.WarnContext(ctx, "recover failed", slog.Any("error", err))
			}
		})
	})
	g.Go(func() error {
		return every(ctx, cfg.LagInterval, func(ctx context.Context) {
			if _, err := e.UpdateLag(ctx); err != nil {
				e.log.WarnContext(ctx, "lag query failed", slog.Any("error", err))
			}
		})
	})
	return g.Wait()
}

func every(ctx context.Context, d time.Duration, fn func(context.Context)) error {
	t := time.NewTicker(d)
	defer t.Stop()
	fn(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			fn(ctx)
		}
	}
}

// Retry calls fn until it succeeds, backing off between failures like
// RunLoop. It returns ctx.Err() if ctx ends first.
func Retry(ctx context.Context, name string, logger *slog.Logger, cfg LoopConfig, fn func(ctx context.Context) error) error {
	cfg = cfg.withDefaults()
	for failures := 1; ; failures++ {
		stepCtx, cancel := context.WithTimeout(ctx, cfg.StepTimeout)
		err := fn(stepCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d := backoff(cfg.MinBackoff, cfg.MaxBackoff, failures)
		logger.WarnContext(ctx, "attempt failed", slog.String("loop", name), slog.Int("failures", failures),
			slog.Duration("retry_in", d), slog.Any("error", err))
		sleep(ctx, d)
	}
}
