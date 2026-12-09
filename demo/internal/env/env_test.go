package env

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestReaderValues(t *testing.T) {
	r := NewReader(FromMap(map[string]string{
		"S":     " value ",
		"EMPTY": "  ",
		"D":     "1500ms",
		"F":     "0.25",
		"I":     "42",
		"U":     "7",
		"B":     "true",
	}))
	if got := r.String("S", "x"); got != "value" {
		t.Errorf("String = %q", got)
	}
	if got := r.String("EMPTY", "def"); got != "def" {
		t.Errorf("empty value should fall back to default, got %q", got)
	}
	if got := r.Duration("D", 0); got != 1500*time.Millisecond {
		t.Errorf("Duration = %s", got)
	}
	if got := r.Float("F", 0); got != 0.25 {
		t.Errorf("Float = %v", got)
	}
	if got := r.Int("I", 0); got != 42 {
		t.Errorf("Int = %v", got)
	}
	if got, ok := r.Uint64("U"); !ok || got != 7 {
		t.Errorf("Uint64 = %v, %v", got, ok)
	}
	if _, ok := r.Uint64("MISSING"); ok {
		t.Error("Uint64 of a missing key reported as set")
	}
	if got := r.Bool("B", false); !got {
		t.Error("Bool = false")
	}
	if got := r.Duration("MISSING", time.Second); got != time.Second {
		t.Errorf("Duration default = %s", got)
	}
	if got := r.Required("S"); got != "value" {
		t.Errorf("Required = %q", got)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Err() = %v", err)
	}
}

func TestReaderCollectsErrors(t *testing.T) {
	r := NewReader(FromMap(map[string]string{
		"D": "later",
		"F": "half",
		"I": "1.5",
		"U": "-3",
		"B": "maybe",
	}))
	r.Duration("D", time.Second)
	r.Float("F", 1)
	r.Int("I", 1)
	r.Uint64("U")
	r.Bool("B", false)
	r.Required("NEEDED")
	r.Fail(errors.New("custom check"))
	r.Fail(nil)
	err := r.Err()
	if err == nil {
		t.Fatal("Err() = nil")
	}
	for _, want := range []string{"D:", "F:", "I:", "U:", "B:", "NEEDED is required", "custom check"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}
