// Package pause draws the artificial pauses that the demo services insert
// between reading a value and writing it back under a distributed lock. A
// pause longer than the lock TTL is what turns an ordinary read-modify-write
// into a stale write, so the distribution of pauses is the main knob of the
// experiments.
package pause

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

// Dist names a pause distribution.
type Dist string

// Supported distributions.
const (
	DistNone        Dist = "none"
	DistFixed       Dist = "fixed"
	DistExponential Dist = "exponential"
	DistLogNormal   Dist = "lognormal"
	DistPareto      Dist = "pareto"
)

// ParseDist accepts a distribution name in any case.
func ParseDist(s string) (Dist, error) {
	d := Dist(strings.ToLower(strings.TrimSpace(s)))
	switch d {
	case DistNone, DistFixed, DistExponential, DistLogNormal, DistPareto:
		return d, nil
	case "":
		return DistNone, nil
	default:
		return "", fmt.Errorf("unknown pause distribution %q", s)
	}
}

// Config describes when and how long a service pauses. Only the parameters of
// the selected distribution are used.
type Config struct {
	Dist Dist
	// Probability that a single operation pauses at all, in [0, 1].
	Probability float64
	// Fixed is the pause of the fixed distribution.
	Fixed time.Duration
	// Mean of the exponential distribution.
	Mean time.Duration
	// Median and Sigma of the log-normal distribution: the pause is
	// Median * exp(Sigma * N(0, 1)). The median is easier to reason about
	// than mu in log-seconds.
	Median time.Duration
	Sigma  float64
	// Scale (x_m) and Alpha of the Pareto distribution.
	Scale time.Duration
	Alpha float64
	// Max caps a single pause; zero means no cap. Heavy tails otherwise
	// produce pauses longer than any HTTP timeout.
	Max time.Duration
	// Seed of the generator; the same seed gives the same sequence.
	Seed uint64
}

// Validate checks that the parameters of the selected distribution are usable.
func (c Config) Validate() error {
	var errs []error
	if c.Probability < 0 || c.Probability > 1 || math.IsNaN(c.Probability) {
		errs = append(errs, fmt.Errorf("pause probability %v is outside [0, 1]", c.Probability))
	}
	if c.Max < 0 {
		errs = append(errs, fmt.Errorf("pause max %s is negative", c.Max))
	}
	switch c.Dist {
	case DistNone:
	case DistFixed:
		if c.Fixed < 0 {
			errs = append(errs, fmt.Errorf("fixed pause %s is negative", c.Fixed))
		}
	case DistExponential:
		if c.Mean <= 0 {
			errs = append(errs, errors.New("exponential pause needs a positive mean"))
		}
	case DistLogNormal:
		if c.Median <= 0 {
			errs = append(errs, errors.New("lognormal pause needs a positive median"))
		}
		if c.Sigma <= 0 || math.IsNaN(c.Sigma) {
			errs = append(errs, errors.New("lognormal pause needs a positive sigma"))
		}
	case DistPareto:
		if c.Scale <= 0 {
			errs = append(errs, errors.New("pareto pause needs a positive scale"))
		}
		if c.Alpha <= 0 || math.IsNaN(c.Alpha) {
			errs = append(errs, errors.New("pareto pause needs a positive alpha"))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown pause distribution %q", c.Dist))
	}
	return errors.Join(errs...)
}

// String renders the parameters that matter for the selected distribution,
// for startup logs.
func (c Config) String() string {
	switch c.Dist {
	case DistFixed:
		return fmt.Sprintf("fixed(%s) p=%g", c.Fixed, c.Probability)
	case DistExponential:
		return fmt.Sprintf("exponential(mean=%s) p=%g", c.Mean, c.Probability)
	case DistLogNormal:
		return fmt.Sprintf("lognormal(median=%s, sigma=%g) p=%g", c.Median, c.Sigma, c.Probability)
	case DistPareto:
		return fmt.Sprintf("pareto(scale=%s, alpha=%g) p=%g", c.Scale, c.Alpha, c.Probability)
	default:
		return string(DistNone)
	}
}

// Sampler draws pauses. It is safe for concurrent use; requests share one
// generator so that a seed reproduces the whole run, not one request.
type Sampler struct {
	cfg Config
	mu  sync.Mutex
	rng *rand.Rand
}

// NewSampler validates cfg and seeds the generator.
func NewSampler(cfg Config) (*Sampler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Sampler{
		cfg: cfg,
		rng: rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15)), //nolint:gosec // reproducible experiment noise, not security
	}, nil
}

// Config returns the configuration the sampler was built with.
func (s *Sampler) Config() Config { return s.cfg }

// Next returns the next pause, zero when this operation does not pause.
func (s *Sampler) Next() time.Duration {
	if s.cfg.Dist == DistNone {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rng.Float64() >= s.cfg.Probability {
		return 0
	}
	var seconds float64
	switch s.cfg.Dist {
	case DistFixed:
		return s.limit(s.cfg.Fixed)
	case DistExponential:
		seconds = s.rng.ExpFloat64() * s.cfg.Mean.Seconds()
	case DistLogNormal:
		seconds = s.cfg.Median.Seconds() * math.Exp(s.cfg.Sigma*s.rng.NormFloat64())
	case DistPareto:
		// 1-U is in (0, 1], so the power never divides by zero.
		u := 1 - s.rng.Float64()
		seconds = s.cfg.Scale.Seconds() / math.Pow(u, 1/s.cfg.Alpha)
	}
	return s.limit(fromSeconds(seconds))
}

func (s *Sampler) limit(d time.Duration) time.Duration {
	if s.cfg.Max > 0 && d > s.cfg.Max {
		return s.cfg.Max
	}
	return d
}

// fromSeconds converts without overflowing: Pareto with a small alpha easily
// produces values beyond the range of time.Duration.
func fromSeconds(s float64) time.Duration {
	ns := s * float64(time.Second)
	if ns >= math.MaxInt64 || math.IsInf(ns, 1) {
		return time.Duration(math.MaxInt64)
	}
	if ns <= 0 || math.IsNaN(ns) {
		return 0
	}
	return time.Duration(ns)
}
