package pause

import (
	"time"

	"github.com/IlyaChern12/rubicon/demo/internal/env"
)

// Environment variables read by FromEnv. The Java service reads the same
// names, so one .env file configures both stacks.
const (
	EnvDist        = "PAUSE_DIST"
	EnvProbability = "PAUSE_PROBABILITY"
	EnvFixed       = "PAUSE_FIXED"
	EnvMean        = "PAUSE_MEAN"
	EnvMedian      = "PAUSE_MEDIAN"
	EnvSigma       = "PAUSE_SIGMA"
	EnvScale       = "PAUSE_SCALE"
	EnvAlpha       = "PAUSE_ALPHA"
	EnvMax         = "PAUSE_MAX"
	EnvSeed        = "PAUSE_SEED"
)

// FromEnv reads the pause configuration. Without PAUSE_SEED the seed comes
// from the clock; the service logs it so the run can be repeated.
func FromEnv(r *env.Reader, now func() time.Time) Config {
	dist, err := ParseDist(r.String(EnvDist, string(DistNone)))
	r.Fail(err)
	seed, ok := r.Uint64(EnvSeed)
	if !ok {
		seed = uint64(now().UnixNano()) //nolint:gosec // sign does not matter for a seed
	}
	cfg := Config{
		Dist:        dist,
		Probability: r.Float(EnvProbability, 1),
		Fixed:       r.Duration(EnvFixed, 0),
		Mean:        r.Duration(EnvMean, time.Second),
		Median:      r.Duration(EnvMedian, time.Second),
		Sigma:       r.Float(EnvSigma, 1),
		Scale:       r.Duration(EnvScale, time.Second),
		Alpha:       r.Float(EnvAlpha, 1.5),
		Max:         r.Duration(EnvMax, 5*time.Minute),
		Seed:        seed,
	}
	if dist != "" {
		r.Fail(cfg.Validate())
	}
	return cfg
}
