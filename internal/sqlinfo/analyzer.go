package sqlinfo

import (
	"container/list"
	"sync"
)

// Defaults of the analyzer cache.
const (
	DefaultCacheEntries = 4096
	// DefaultMaxCachedText keeps huge generated statements (bulk INSERT
	// with literals) out of the cache: they are rarely repeated.
	DefaultMaxCachedText = 16 << 10
)

// Analyzer parses statements and caches results by query text. It is safe
// for concurrent use.
type Analyzer struct {
	maxEntries int
	maxText    int

	mu    sync.Mutex
	ll    *list.List
	items map[string]*list.Element

	hits, misses uint64
}

type cacheEntry struct {
	text   string
	script *Script
	err    error
}

// NewAnalyzer returns an analyzer whose cache holds up to maxEntries query
// texts of at most maxText bytes each. Non-positive values select defaults.
func NewAnalyzer(maxEntries, maxText int) *Analyzer {
	if maxEntries <= 0 {
		maxEntries = DefaultCacheEntries
	}
	if maxText <= 0 {
		maxText = DefaultMaxCachedText
	}
	return &Analyzer{
		maxEntries: maxEntries,
		maxText:    maxText,
		ll:         list.New(),
		items:      make(map[string]*list.Element),
	}
}

// Analyze returns the analysis of sql. The returned script is shared
// between callers and must not be modified. Parse errors are cached too,
// so a broken statement repeated in a loop is parsed once.
func (a *Analyzer) Analyze(sql string) (*Script, error) {
	if len(sql) > a.maxText {
		return Parse(sql)
	}
	a.mu.Lock()
	if el, ok := a.items[sql]; ok {
		a.ll.MoveToFront(el)
		a.hits++
		e := el.Value.(*cacheEntry) //nolint:errcheck // only *cacheEntry is stored
		a.mu.Unlock()
		return e.script, e.err
	}
	a.misses++
	a.mu.Unlock()

	script, err := Parse(sql)

	a.mu.Lock()
	defer a.mu.Unlock()
	if el, ok := a.items[sql]; ok {
		a.ll.MoveToFront(el)
		return script, err
	}
	a.items[sql] = a.ll.PushFront(&cacheEntry{text: sql, script: script, err: err})
	for a.ll.Len() > a.maxEntries {
		last := a.ll.Back()
		a.ll.Remove(last)
		delete(a.items, last.Value.(*cacheEntry).text) //nolint:errcheck // only *cacheEntry is stored
	}
	return script, err
}

// Stats returns cache hits, misses and the current number of entries.
func (a *Analyzer) Stats() (hits, misses uint64, entries int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hits, a.misses, a.ll.Len()
}
