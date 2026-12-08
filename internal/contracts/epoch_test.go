package contracts

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestEpochCompare(t *testing.T) {
	tests := []struct {
		name string
		a, b Epoch
		want int
	}{
		{"equal zero", Epoch{}, Epoch{}, 0},
		{"equal", Epoch{3, 7}, Epoch{3, 7}, 0},
		{"lower counter", Epoch{3, 6}, Epoch{3, 7}, -1},
		{"higher counter", Epoch{3, 8}, Epoch{3, 7}, 1},
		{"generation wins over counter", Epoch{4, 1}, Epoch{3, 100}, 1},
		{"lower generation", Epoch{2, 100}, Epoch{3, 1}, -1},
		{"zero below any", Epoch{}, Epoch{0, 1}, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Compare(tt.b); got != tt.want {
				t.Fatalf("%v.Compare(%v) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
			if got := tt.b.Compare(tt.a); got != -tt.want {
				t.Fatalf("%v.Compare(%v) = %d, want %d", tt.b, tt.a, got, -tt.want)
			}
		})
	}
}

func TestEpochIsZero(t *testing.T) {
	if !(Epoch{}).IsZero() {
		t.Fatal("0:0 must be zero")
	}
	if (Epoch{0, 1}).IsZero() || (Epoch{1, 0}).IsZero() {
		t.Fatal("non-zero epoch reported as zero")
	}
}

func TestParseEpoch(t *testing.T) {
	tests := []struct {
		in      string
		want    Epoch
		wantErr bool
	}{
		{"3:7", Epoch{3, 7}, false},
		{"0:0", Epoch{}, false},
		{"9223372036854775807:1", Epoch{9223372036854775807, 1}, false},
		{"", Epoch{}, true},
		{"3", Epoch{}, true},
		{"3:", Epoch{}, true},
		{":7", Epoch{}, true},
		{"-1:7", Epoch{}, true},
		{"+1:7", Epoch{}, true},
		{"3:-7", Epoch{}, true},
		{"3:7:1", Epoch{}, true},
		{"a:b", Epoch{}, true},
		{"9223372036854775808:1", Epoch{}, true},
		{" 3:7", Epoch{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseEpoch(tt.in)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidEpoch) {
					t.Fatalf("ParseEpoch(%q) error = %v, want ErrInvalidEpoch", tt.in, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseEpoch(%q): %v", tt.in, err)
			}
			if got != tt.want {
				t.Fatalf("ParseEpoch(%q) = %v, want %v", tt.in, got, tt.want)
			}
			if got.String() != tt.in {
				t.Fatalf("String() = %q, want %q", got.String(), tt.in)
			}
		})
	}
}

func TestEpochJSON(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    Epoch
		wantErr bool
	}{
		{"string", `"3:8"`, Epoch{3, 8}, false},
		{"number", `38`, Epoch{}, true},
		{"bad text", `"3-8"`, Epoch{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e Epoch
			err := json.Unmarshal([]byte(tt.in), &e)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Unmarshal(%s) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if !tt.wantErr && e != tt.want {
				t.Fatalf("Unmarshal(%s) = %v, want %v", tt.in, e, tt.want)
			}
		})
	}

	b, err := json.Marshal(Epoch{3, 8})
	if err != nil || string(b) != `"3:8"` {
		t.Fatalf("Marshal = %s, %v", b, err)
	}
}

func TestEpochSetJSON(t *testing.T) {
	set := EpochSet{"lock:account:42": {3, 8}}
	b, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"lock:account:42":"3:8"}` {
		t.Fatalf("Marshal = %s", b)
	}
	var back EpochSet
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back["lock:account:42"] != (Epoch{3, 8}) {
		t.Fatalf("round trip = %v", back)
	}
}

func FuzzParseEpoch(f *testing.F) {
	for _, s := range []string{"3:7", "0:0", "-1:2", "1:", ":", "9223372036854775807:9223372036854775807"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		e, err := ParseEpoch(s)
		if err != nil {
			return
		}
		if e.Generation < 0 || e.Counter < 0 {
			t.Fatalf("negative epoch %v from %q", e, s)
		}
		back, err := ParseEpoch(e.String())
		if err != nil || back != e {
			t.Fatalf("round trip of %q: %v, %v", s, back, err)
		}
	})
}
