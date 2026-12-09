package pause

import (
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/demo/internal/env"
)

func TestParseDist(t *testing.T) {
	tests := []struct {
		in      string
		want    Dist
		wantErr bool
	}{
		{in: "fixed", want: DistFixed},
		{in: " LogNormal ", want: DistLogNormal},
		{in: "", want: DistNone},
		{in: "pareto", want: DistPareto},
		{in: "weibull", wantErr: true},
	}
	for _, tt := range tests {
		got, err := ParseDist(tt.in)
		if (err != nil) != tt.wantErr {
			t.Fatalf("ParseDist(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
		}
		if got != tt.want {
			t.Errorf("ParseDist(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{name: "none", cfg: Config{Dist: DistNone}},
		{name: "fixed", cfg: Config{Dist: DistFixed, Fixed: time.Minute, Probability: 1}},
		{name: "probability above one", cfg: Config{Dist: DistNone, Probability: 1.5}, wantErr: "outside [0, 1]"},
		{name: "probability NaN", cfg: Config{Dist: DistNone, Probability: math.NaN()}, wantErr: "outside [0, 1]"},
		{name: "negative fixed", cfg: Config{Dist: DistFixed, Fixed: -time.Second}, wantErr: "negative"},
		{name: "exponential without mean", cfg: Config{Dist: DistExponential}, wantErr: "positive mean"},
		{name: "lognormal without sigma", cfg: Config{Dist: DistLogNormal, Median: time.Second}, wantErr: "positive sigma"},
		{name: "lognormal without median", cfg: Config{Dist: DistLogNormal, Sigma: 1}, wantErr: "positive median"},
		{name: "pareto without alpha", cfg: Config{Dist: DistPareto, Scale: time.Second}, wantErr: "positive alpha"},
		{name: "pareto without scale", cfg: Config{Dist: DistPareto, Alpha: 2}, wantErr: "positive scale"},
		{name: "negative max", cfg: Config{Dist: DistNone, Max: -1}, wantErr: "max"},
		{name: "unknown", cfg: Config{Dist: "weibull"}, wantErr: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestSamplerFixedAndNone(t *testing.T) {
	s, err := NewSampler(Config{Dist: DistFixed, Fixed: 60 * time.Second, Probability: 1})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if got := s.Next(); got != 60*time.Second {
			t.Fatalf("Next() = %s, want 60s", got)
		}
	}
	none, err := NewSampler(Config{Dist: DistNone, Probability: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := none.Next(); got != 0 {
		t.Fatalf("none Next() = %s, want 0", got)
	}
}

func TestSamplerProbability(t *testing.T) {
	const n = 20000
	s, err := NewSampler(Config{Dist: DistFixed, Fixed: time.Millisecond, Probability: 0.25, Seed: 7})
	if err != nil {
		t.Fatal(err)
	}
	paused := 0
	for range n {
		if s.Next() > 0 {
			paused++
		}
	}
	// Binomial standard deviation is about 61 here; 5 sigma keeps the test
	// deterministic for this seed and meaningful for any other.
	if got := float64(paused) / n; math.Abs(got-0.25) > 0.015 {
		t.Fatalf("paused share = %.3f, want about 0.25", got)
	}
}

func TestSamplerSeedReproducible(t *testing.T) {
	cfg := Config{Dist: DistExponential, Mean: time.Second, Probability: 0.5, Seed: 42}
	a, _ := NewSampler(cfg)
	b, _ := NewSampler(cfg)
	for i := range 100 {
		if x, y := a.Next(), b.Next(); x != y {
			t.Fatalf("draw %d differs: %s vs %s", i, x, y)
		}
	}
}

// TestSamplerDistributions checks the median of each distribution against its
// closed form: exponential ln2*mean, lognormal median, Pareto scale*2^(1/alpha).
func TestSamplerDistributions(t *testing.T) {
	tests := []struct {
		name   string
		cfg    Config
		median float64
	}{
		{name: "exponential", cfg: Config{Dist: DistExponential, Mean: 2 * time.Second}, median: 2 * math.Ln2},
		{name: "lognormal", cfg: Config{Dist: DistLogNormal, Median: 3 * time.Second, Sigma: 0.5}, median: 3},
		{name: "pareto", cfg: Config{Dist: DistPareto, Scale: time.Second, Alpha: 2}, median: math.Sqrt2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.Probability = 1
			tt.cfg.Seed = 1
			s, err := NewSampler(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			const n = 20001
			xs := make([]float64, n)
			for i := range xs {
				xs[i] = s.Next().Seconds()
				if xs[i] <= 0 {
					t.Fatalf("draw %d = %v, want positive", i, xs[i])
				}
			}
			sort.Float64s(xs)
			got := xs[n/2]
			if rel := math.Abs(got-tt.median) / tt.median; rel > 0.05 {
				t.Fatalf("median = %.3f, want %.3f (rel err %.3f)", got, tt.median, rel)
			}
		})
	}
}

func TestSamplerMaxCapsTail(t *testing.T) {
	s, err := NewSampler(Config{Dist: DistPareto, Scale: time.Second, Alpha: 0.05, Probability: 1, Max: 10 * time.Second, Seed: 3})
	if err != nil {
		t.Fatal(err)
	}
	for range 1000 {
		if got := s.Next(); got > 10*time.Second {
			t.Fatalf("Next() = %s, want at most 10s", got)
		}
	}
}

func TestFromSecondsBounds(t *testing.T) {
	tests := []struct {
		in   float64
		want time.Duration
	}{
		{in: 1.5, want: 1500 * time.Millisecond},
		{in: math.Inf(1), want: time.Duration(math.MaxInt64)},
		{in: 1e30, want: time.Duration(math.MaxInt64)},
		{in: -1, want: 0},
		{in: math.NaN(), want: 0},
	}
	for _, tt := range tests {
		if got := fromSeconds(tt.in); got != tt.want {
			t.Errorf("fromSeconds(%v) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestFromEnv(t *testing.T) {
	clock := func() time.Time { return time.Unix(0, 99) }
	r := env.NewReader(env.FromMap(map[string]string{
		EnvDist:        "lognormal",
		EnvProbability: "0.1",
		EnvMedian:      "2s",
		EnvSigma:       "0.7",
		EnvMax:         "1m",
	}))
	cfg := FromEnv(r, clock)
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	want := Config{
		Dist: DistLogNormal, Probability: 0.1, Mean: time.Second, Median: 2 * time.Second, Sigma: 0.7,
		Scale: time.Second, Alpha: 1.5, Max: time.Minute, Seed: 99,
	}
	if cfg != want {
		t.Fatalf("FromEnv() = %+v, want %+v", cfg, want)
	}
	if !strings.HasPrefix(cfg.String(), "lognormal(median=2s") {
		t.Errorf("String() = %q", cfg.String())
	}
}

func TestFromEnvErrors(t *testing.T) {
	r := env.NewReader(env.FromMap(map[string]string{
		EnvDist:  "fixed",
		EnvFixed: "soon",
		EnvSeed:  "-1",
	}))
	FromEnv(r, time.Now)
	err := r.Err()
	if err == nil {
		t.Fatal("want errors for bad PAUSE_FIXED and PAUSE_SEED")
	}
	for _, key := range []string{EnvFixed, EnvSeed} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error %q does not mention %s", err, key)
		}
	}
}

func TestConfigString(t *testing.T) {
	tests := []struct {
		cfg  Config
		want string
	}{
		{cfg: Config{Dist: DistFixed, Fixed: time.Minute, Probability: 1}, want: "fixed(1m0s) p=1"},
		{cfg: Config{Dist: DistExponential, Mean: time.Second, Probability: 0.5}, want: "exponential(mean=1s) p=0.5"},
		{cfg: Config{Dist: DistPareto, Scale: time.Second, Alpha: 2, Probability: 1}, want: "pareto(scale=1s, alpha=2) p=1"},
		{cfg: Config{Dist: DistNone}, want: "none"},
	}
	for _, tt := range tests {
		if got := tt.cfg.String(); got != tt.want {
			t.Errorf("String() = %q, want %q", got, tt.want)
		}
	}
}
