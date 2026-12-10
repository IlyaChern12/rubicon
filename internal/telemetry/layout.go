package telemetry

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// maxEdgeUS keeps every edge exact in a float64, which is how the lease
// model reads the counts back from JSON.
const maxEdgeUS = 1 << 53

// Layout is the geometry of a logarithmic hold-time histogram, the same as
// Layout in models/lease-ttl: integer edges e_i = round(MinUS * 2^(i/SubBuckets))
// in microseconds for i = 0..SubBuckets*Octaves. Bucket 0 is [0, e_0), bucket
// i is [e_{i-1}, e_i) and the last bucket is the overflow [e_last, inf).
type Layout struct {
	MinUS      int64 `json:"min_us"`
	SubBuckets int   `json:"sub_buckets"`
	Octaves    int   `json:"octaves"`
}

// DefaultLayout is the layout the lease model uses by default: 9 % wide
// buckets from 100 us to about 56 min.
func DefaultLayout() Layout {
	return Layout{MinUS: 100, SubBuckets: 8, Octaves: 25}
}

// Validate checks that the edges are strictly increasing and stay exact.
func (l Layout) Validate() error {
	if l.MinUS < 1 || l.SubBuckets < 1 || l.Octaves < 1 {
		return fmt.Errorf("telemetry: invalid layout %+v", l)
	}
	if l.Octaves >= 53 || l.MinUS > maxEdgeUS>>l.Octaves {
		return fmt.Errorf("telemetry: layout %+v reaches beyond 2^53 us", l)
	}
	e := l.Edges()
	for i := 1; i < len(e); i++ {
		if e[i] <= e[i-1] {
			return errors.New("telemetry: min_us is too small for this many sub_buckets: edges collide")
		}
	}
	return nil
}

// Buckets is the number of buckets including underflow and overflow.
func (l Layout) Buckets() int {
	return l.SubBuckets*l.Octaves + 2
}

// Edges returns the finite bucket edges in microseconds. The arithmetic
// mirrors numpy.rint(min_us * exp2(i / sub_buckets)): rounding half to even
// of a float64 product, so both sides agree bit for bit.
func (l Layout) Edges() []int64 {
	n := l.SubBuckets*l.Octaves + 1
	e := make([]int64, n)
	for i := range n {
		v := float64(l.MinUS) * math.Exp2(float64(i)/float64(l.SubBuckets))
		e[i] = int64(math.RoundToEven(v))
	}
	return e
}

// edges is a Layout with its edges computed once.
type edges struct {
	layout Layout
	us     []int64
}

func newEdges(l Layout) (*edges, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	return &edges{layout: l, us: l.Edges()}, nil
}

// index returns the bucket of a hold time: the number of edges <= d in
// microseconds. Negative durations land in bucket 0.
func (e *edges) index(d time.Duration) int {
	us := d.Microseconds()
	return sort.Search(len(e.us), func(i int) bool { return e.us[i] > us })
}

// upper returns the exclusive upper bound of bucket i in seconds, +Inf for
// the overflow bucket.
func (e *edges) upper(i int) float64 {
	if i >= len(e.us) {
		return math.Inf(1)
	}
	return float64(e.us[i]) / 1e6
}
