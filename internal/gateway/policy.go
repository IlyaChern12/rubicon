package gateway

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Querier is the part of pgxpool.Pool the caches need.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

const activeMappingsQuery = `
SELECT cv.version, lm.table_name, lm.mode, lm.lock_key_pattern
  FROM fence.config_version cv
  LEFT JOIN fence.lock_mapping lm ON lm.config_version = cv.version
 WHERE cv.status = 'active'
 ORDER BY length(lm.lock_key_pattern) DESC, lm.id`

// latestTTLQuery takes the newest recommendation of every pattern.
const latestTTLQuery = `
SELECT DISTINCT ON (pattern) pattern, ttl_ms
  FROM fence.ttl_recommendation
 ORDER BY pattern, computed_at DESC`

type policySnapshot struct {
	version  int64
	tables   map[string]contracts.Mode
	mappings []contracts.Mapping
}

// Policy is the set of protected tables of the active mapping version. It
// implements pgproxy.TablePolicy. The triggers decide on violations
// themselves; the proxy needs the tables only to fail closed when Redis is
// unavailable, so a policy a few seconds old is good enough.
type Policy struct {
	db  Querier
	cur atomic.Pointer[policySnapshot]
}

// NewPolicy returns an empty policy: no table is protected until the first
// successful Refresh.
func NewPolicy(db Querier) *Policy {
	p := &Policy{db: db}
	p.cur.Store(&policySnapshot{tables: map[string]contracts.Mode{}})
	return p
}

// TableMode implements pgproxy.TablePolicy.
func (p *Policy) TableMode(table string) (contracts.Mode, bool) {
	m, ok := p.cur.Load().tables[strings.ToLower(table)]
	return m, ok
}

// Version returns the active config_version, 0 when none is active.
func (p *Policy) Version() int64 { return p.cur.Load().version }

// Tables returns the number of protected tables.
func (p *Policy) Tables() int { return len(p.cur.Load().tables) }

// Mappings returns the lock key patterns of the active version, the most
// specific first. Only LockKeyPattern is set.
func (p *Policy) Mappings() []contracts.Mapping { return p.cur.Load().mappings }

// Refresh reads the active mappings. It reports whether the version changed.
func (p *Policy) Refresh(ctx context.Context) (bool, error) {
	rows, err := p.db.Query(ctx, activeMappingsQuery)
	if err != nil {
		return false, fmt.Errorf("read active mappings: %w", err)
	}
	next := &policySnapshot{tables: map[string]contracts.Mode{}}
	for rows.Next() {
		var (
			version int64
			table   *string
			mode    *string
			pattern *string
		)
		if err := rows.Scan(&version, &table, &mode, &pattern); err != nil {
			rows.Close()
			return false, fmt.Errorf("read active mappings: %w", err)
		}
		next.version = version
		if table == nil || mode == nil {
			continue
		}
		if pattern != nil {
			next.mappings = append(next.mappings, contracts.Mapping{LockKeyPattern: *pattern})
		}
		m := contracts.Mode(*mode)
		key := strings.ToLower(*table)
		// One table can appear in one mapping per version (unique), but be
		// strict anyway: protect wins.
		if prev, ok := next.tables[key]; !ok || prev != contracts.ModeProtect {
			next.tables[key] = m
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read active mappings: %w", err)
	}
	prev := p.cur.Swap(next)
	return prev.version != next.version || !sameTables(prev.tables, next.tables), nil
}

func sameTables(a, b map[string]contracts.Mode) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

type ttlRule struct {
	pattern string
	re      *regexp.Regexp
	ttl     time.Duration
}

// TTLCache holds the newest lease recommendation of every lock key pattern.
// It implements redisproxy.TTLSource. The proxy only ever raises PX with it,
// so a stale entry can make a lease longer than needed but never shorter.
type TTLCache struct {
	db    Querier
	rules atomic.Pointer[[]ttlRule]
}

// NewTTLCache returns an empty cache.
func NewTTLCache(db Querier) *TTLCache {
	c := &TTLCache{db: db}
	c.rules.Store(&[]ttlRule{})
	return c
}

// Recommend implements redisproxy.TTLSource. The longest matching pattern
// wins, as in fence.key_policy.
func (c *TTLCache) Recommend(key contracts.LockKey) (time.Duration, bool) {
	for _, r := range *c.rules.Load() {
		if r.re.MatchString(string(key)) {
			return r.ttl, true
		}
	}
	return 0, false
}

// Len returns the number of patterns with a recommendation.
func (c *TTLCache) Len() int { return len(*c.rules.Load()) }

// Refresh reads the recommendations.
func (c *TTLCache) Refresh(ctx context.Context) error {
	rows, err := c.db.Query(ctx, latestTTLQuery)
	if err != nil {
		return fmt.Errorf("read ttl recommendations: %w", err)
	}
	var rules []ttlRule
	for rows.Next() {
		var (
			pattern string
			ttlMS   int64
		)
		if err := rows.Scan(&pattern, &ttlMS); err != nil {
			rows.Close()
			return fmt.Errorf("read ttl recommendations: %w", err)
		}
		re, err := PatternRegexp(pattern)
		if err != nil {
			continue
		}
		rules = append(rules, ttlRule{pattern: pattern, re: re, ttl: time.Duration(ttlMS) * time.Millisecond})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read ttl recommendations: %w", err)
	}
	slices.SortStableFunc(rules, func(a, b ttlRule) int {
		return cmp.Compare(len(b.pattern), len(a.pattern))
	})
	c.rules.Store(&rules)
	return nil
}

var placeholder = regexp.MustCompile(`\\\{[^{}\\]*\\\}`)

// PatternRegexp compiles a lock key pattern such as "lock:account:{id}"
// the way fence.pattern_regex does: literal text, and every {name} matches
// one or more characters.
func PatternRegexp(pattern string) (*regexp.Regexp, error) {
	quoted := regexp.QuoteMeta(pattern)
	expr := "^" + placeholder.ReplaceAllString(quoted, ".+") + "$"
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("pattern %q: %w", pattern, err)
	}
	return re, nil
}
