package telemetry

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const vectorsDir = "../../models/lease-ttl/vectors"

func TestLayoutEdgesMatchLeaseModel(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(vectorsDir, "layout.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Layout   Layout  `json:"layout"`
		NBuckets int     `json:"n_buckets"`
		EdgesUS  []int64 `json:"edges_us"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Layout != DefaultLayout() {
		t.Fatalf("model default layout %+v, ours %+v", v.Layout, DefaultLayout())
	}
	if got := v.Layout.Buckets(); got != v.NBuckets {
		t.Fatalf("buckets: got %d, model %d", got, v.NBuckets)
	}
	if got := v.Layout.Edges(); !slices.Equal(got, v.EdgesUS) {
		t.Fatalf("edges differ from the model:\n got %v\nwant %v", got, v.EdgesUS)
	}
}

func TestLayoutValidate(t *testing.T) {
	tests := []struct {
		name string
		l    Layout
		ok   bool
	}{
		{"default", DefaultLayout(), true},
		{"custom", Layout{MinUS: 1000, SubBuckets: 4, Octaves: 20}, true},
		{"zero min", Layout{MinUS: 0, SubBuckets: 8, Octaves: 25}, false},
		{"zero sub", Layout{MinUS: 100, SubBuckets: 0, Octaves: 25}, false},
		{"zero octaves", Layout{MinUS: 100, SubBuckets: 8, Octaves: 0}, false},
		{"beyond 2^53", Layout{MinUS: 1 << 30, SubBuckets: 1, Octaves: 30}, false},
		{"colliding edges", Layout{MinUS: 1, SubBuckets: 16, Octaves: 4}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.l.Validate()
			if (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestBucketIndex(t *testing.T) {
	e, err := newEdges(DefaultLayout())
	if err != nil {
		t.Fatal(err)
	}
	last := len(e.us)
	tests := []struct {
		d    time.Duration
		want int
	}{
		{0, 0},
		{-time.Second, 0},
		{99 * time.Microsecond, 0},
		{100 * time.Microsecond, 1}, // edges are inclusive lower bounds
		{108*time.Microsecond + 999*time.Nanosecond, 1},
		{109 * time.Microsecond, 2},
		{200 * time.Microsecond, 9},
		{time.Duration(e.us[last-1]) * time.Microsecond, last},
		{24 * time.Hour, last},
	}
	for _, tt := range tests {
		if got := e.index(tt.d); got != tt.want {
			t.Errorf("index(%s) = %d, want %d", tt.d, got, tt.want)
		}
	}
	if !math.IsInf(e.upper(last), 1) || e.upper(0) != 100e-6 {
		t.Errorf("upper bounds: %v %v", e.upper(0), e.upper(last))
	}
}

func TestHistogramRecordAndMerge(t *testing.T) {
	a, _ := NewHistogram(DefaultLayout())
	b, _ := NewHistogram(DefaultLayout())
	for _, d := range []time.Duration{50 * time.Microsecond, time.Millisecond, time.Millisecond, 3 * time.Second} {
		a.Record(d)
	}
	b.Record(time.Hour * 2)
	if err := a.Merge(b); err != nil {
		t.Fatal(err)
	}
	if a.Count() != 5 || a.Max() != 2*time.Hour {
		t.Fatalf("count %d max %s", a.Count(), a.Max())
	}
	c := a.Counts()
	if c[0] != 1 || c[len(c)-1] != 1 || c[a.edges.index(time.Millisecond)] != 2 {
		t.Fatalf("unexpected counts %v", c)
	}
	other, _ := NewHistogram(Layout{MinUS: 1000, SubBuckets: 4, Octaves: 20})
	if err := a.Merge(other); err == nil {
		t.Fatal("merge across layouts succeeded")
	}
}

func TestHistogramEncodingRoundTrip(t *testing.T) {
	h, _ := NewHistogram(DefaultLayout())
	for i := range 1000 {
		h.Record(time.Duration(i) * 137 * time.Microsecond)
	}
	b, err := h.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte(`{"layout":{"min_us":100,"sub_buckets":8,"octaves":25},"counts":[`)) {
		t.Fatalf("unexpected encoding %.80s", b)
	}
	got, err := DecodeHistogram(b)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Counts(), h.Counts()) || got.Count() != h.Count() {
		t.Fatal("counts changed in a round trip")
	}
	if got.Max() > h.Max() || got.edges.index(got.Max()) != h.edges.index(h.Max()) {
		t.Fatalf("decoded max %s is not the lower edge of the bucket of %s", got.Max(), h.Max())
	}
}

func TestDecodeHistogramRejects(t *testing.T) {
	tests := map[string]string{
		"not json":      `\x00`,
		"bad layout":    `{"layout":{"min_us":0,"sub_buckets":8,"octaves":25},"counts":[]}`,
		"short counts":  `{"layout":{"min_us":100,"sub_buckets":1,"octaves":1},"counts":[1,2]}`,
		"negative":      `{"layout":{"min_us":100,"sub_buckets":1,"octaves":1},"counts":[1,-2,3]}`,
		"fractional":    `{"layout":{"min_us":100,"sub_buckets":1,"octaves":1},"counts":[1,2.5,3]}`,
		"overflow":      `{"layout":{"min_us":100,"sub_buckets":1,"octaves":1},"counts":[18446744073709551615,1,0]}`,
		"missing count": `{"layout":{"min_us":100,"sub_buckets":1,"octaves":1}}`,
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeHistogram([]byte(in)); err == nil {
				t.Fatal("decoded")
			}
		})
	}
}

// Every undecayed histogram of the lease model vectors decodes, and encodes
// back to the same counts: the control plane can hand the stored value to
// the model unchanged.
func TestHistogramDecodesLeaseModelVectors(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(vectorsDir, "[0-9]*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no vectors: %v", err)
	}
	decoded := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Input struct {
				Histogram json.RawMessage `json:"histogram"`
			} `json:"input"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		var probe struct {
			EffectiveN *float64 `json:"effective_n"`
		}
		if v.Input.Histogram == nil || json.Unmarshal(v.Input.Histogram, &probe) != nil || probe.EffectiveN != nil {
			continue
		}
		h, err := DecodeHistogram(v.Input.Histogram)
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
		again, err := h.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		var want, got any
		_ = json.Unmarshal(v.Input.Histogram, &want)
		_ = json.Unmarshal(again, &got)
		if !jsonEqual(want, got) {
			t.Fatalf("%s: re-encoded histogram differs", filepath.Base(f))
		}
		decoded++
	}
	if decoded == 0 {
		t.Fatal("no vector histogram was checked")
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
