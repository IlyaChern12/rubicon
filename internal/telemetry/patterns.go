package telemetry

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Pattern values for keys no mapping matches.
const (
	// PatternUnstructured stands for keys without a ':' separator.
	PatternUnstructured = "*"
	// PatternOther collects keys once the limit of generalized patterns is
	// reached, so that unknown traffic cannot grow the pattern label.
	PatternOther = "other"
)

// DefaultMaxGeneralized bounds the patterns derived from unmatched keys.
const DefaultMaxGeneralized = 32

var placeholder = regexp.MustCompile(`\{[A-Za-z_][A-Za-z0-9_]*\}`)

// compilePattern turns a lock_key_pattern such as "lock:account:{id}" into
// an anchored expression; every placeholder matches one or more characters.
func compilePattern(p string) (*regexp.Regexp, error) {
	if p == "" {
		return nil, fmt.Errorf("telemetry: empty lock key pattern")
	}
	var b strings.Builder
	b.WriteString("^")
	last := 0
	for _, loc := range placeholder.FindAllStringIndex(p, -1) {
		b.WriteString(regexp.QuoteMeta(p[last:loc[0]]))
		b.WriteString("(?:.+?)")
		last = loc[1]
	}
	b.WriteString(regexp.QuoteMeta(p[last:]))
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("telemetry: lock key pattern %q: %w", p, err)
	}
	return re, nil
}

type compiled struct {
	pattern string
	re      *regexp.Regexp
}

// Patterns maps lock keys to the pattern label. Keys matching a mapping get
// its lock_key_pattern; others are generalized to their first segment
// ("lock:sku:7" becomes "lock:*"), at most maxGeneralized distinct values.
// It is safe for concurrent use.
type Patterns struct {
	maxGeneralized int

	mu          sync.RWMutex
	mapped      []compiled
	generalized map[string]struct{}
}

// NewPatterns returns a matcher without mappings.
func NewPatterns(maxGeneralized int) *Patterns {
	if maxGeneralized <= 0 {
		maxGeneralized = DefaultMaxGeneralized
	}
	return &Patterns{maxGeneralized: maxGeneralized, generalized: make(map[string]struct{})}
}

// SetMappings replaces the mapped patterns. The first matching mapping wins,
// in the order given. Already generalized values stay known so that the
// label set does not grow back after a configuration change.
func (p *Patterns) SetMappings(ms []contracts.Mapping) error {
	out := make([]compiled, 0, len(ms))
	seen := make(map[string]bool, len(ms))
	for _, m := range ms {
		if seen[m.LockKeyPattern] {
			continue
		}
		re, err := compilePattern(m.LockKeyPattern)
		if err != nil {
			return fmt.Errorf("mapping %q: %w", m.Name, err)
		}
		seen[m.LockKeyPattern] = true
		out = append(out, compiled{pattern: m.LockKeyPattern, re: re})
	}
	p.mu.Lock()
	p.mapped = out
	p.mu.Unlock()
	return nil
}

// Match returns the pattern label of key.
func (p *Patterns) Match(key contracts.LockKey) string {
	k := string(key)
	p.mu.RLock()
	for _, c := range p.mapped {
		if c.re.MatchString(k) {
			p.mu.RUnlock()
			return c.pattern
		}
	}
	g := generalize(k)
	_, known := p.generalized[g]
	p.mu.RUnlock()
	if known {
		return g
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.generalized[g]; ok {
		return g
	}
	if len(p.generalized) >= p.maxGeneralized {
		return PatternOther
	}
	p.generalized[g] = struct{}{}
	return g
}

// generalize keeps the first ':'-separated segment of the key. A segment
// with a hash tag brace is not a stable prefix, so it is not kept either.
func generalize(key string) string {
	first, _, found := strings.Cut(key, ":")
	if !found || first == "" || strings.ContainsAny(first, "{}") {
		return PatternUnstructured
	}
	return first + ":*"
}
