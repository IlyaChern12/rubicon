package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Histogram counts hold times over a Layout. It is not safe for concurrent
// use; the aggregator guards it.
type Histogram struct {
	edges  *edges
	counts []uint64
	total  uint64
	max    time.Duration
}

// NewHistogram returns an empty histogram over l.
func NewHistogram(l Layout) (*Histogram, error) {
	e, err := newEdges(l)
	if err != nil {
		return nil, err
	}
	return newHistogram(e), nil
}

func newHistogram(e *edges) *Histogram {
	return &Histogram{edges: e, counts: make([]uint64, e.layout.Buckets())}
}

// Layout returns the layout of h.
func (h *Histogram) Layout() Layout { return h.edges.layout }

// Record adds one hold time.
func (h *Histogram) Record(d time.Duration) {
	d = max(d, 0)
	h.counts[h.edges.index(d)]++
	h.total++
	h.max = max(h.max, d)
}

// Count returns the number of recorded hold times.
func (h *Histogram) Count() uint64 { return h.total }

// Max returns the longest recorded hold time.
func (h *Histogram) Max() time.Duration { return h.max }

// Counts returns a copy of the bucket counts.
func (h *Histogram) Counts() []uint64 {
	return append([]uint64(nil), h.counts...)
}

// Merge adds the counts of o, which must have the same layout.
func (h *Histogram) Merge(o *Histogram) error {
	if o.edges.layout != h.edges.layout {
		return fmt.Errorf("telemetry: merge layout %+v into %+v", o.edges.layout, h.edges.layout)
	}
	for i, c := range o.counts {
		h.counts[i] += c
	}
	h.total += o.total
	h.max = max(h.max, o.max)
	return nil
}

// histogramJSON is the representation the lease model reads with
// Histogram.from_dict: layout and the full list of counts.
type histogramJSON struct {
	Layout Layout   `json:"layout"`
	Counts []uint64 `json:"counts"`
}

// MarshalBinary encodes h as the value of fence.hold_histogram.histogram:
// UTF-8 JSON {"layout": {...}, "counts": [...]} (ADR 0014). The maximum is
// stored in its own column and is not part of the encoding.
func (h *Histogram) MarshalBinary() ([]byte, error) {
	b, err := json.Marshal(histogramJSON{Layout: h.edges.layout, Counts: h.counts})
	if err != nil {
		return nil, fmt.Errorf("telemetry: encode histogram: %w", err)
	}
	return b, nil
}

// DecodeHistogram parses the encoding written by MarshalBinary. The maximum
// of a decoded histogram is the lower edge of its highest non-empty bucket.
func DecodeHistogram(b []byte) (*Histogram, error) {
	var raw histogramJSON
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("telemetry: decode histogram: %w", err)
	}
	e, err := newEdges(raw.Layout)
	if err != nil {
		return nil, err
	}
	if len(raw.Counts) != raw.Layout.Buckets() {
		return nil, fmt.Errorf("telemetry: layout %+v has %d buckets, got %d counts",
			raw.Layout, raw.Layout.Buckets(), len(raw.Counts))
	}
	h := &Histogram{edges: e, counts: raw.Counts}
	for i, c := range raw.Counts {
		if h.total+c < h.total {
			return nil, errors.New("telemetry: histogram counts overflow")
		}
		h.total += c
		if c > 0 && i > 0 {
			h.max = time.Duration(e.us[i-1]) * time.Microsecond
		}
	}
	return h, nil
}
