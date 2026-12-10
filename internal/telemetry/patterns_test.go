package telemetry

import (
	"fmt"
	"testing"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func mappings(patterns ...string) []contracts.Mapping {
	ms := make([]contracts.Mapping, 0, len(patterns))
	for i, p := range patterns {
		ms = append(ms, contracts.Mapping{Name: fmt.Sprintf("m%d", i), LockKeyPattern: p})
	}
	return ms
}

func TestPatternsMatch(t *testing.T) {
	p := NewPatterns(0)
	if err := p.SetMappings(mappings("lock:account:{id}", "lock:{tenant}:order:{id}", "lock:account:{id}", "jobs.{name}")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		key, want string
	}{
		{"lock:account:42", "lock:account:{id}"},
		{"lock:account:a:b", "lock:account:{id}"},
		{"lock:acme:order:7", "lock:{tenant}:order:{id}"},
		{"jobs.nightly", "jobs.{name}"},
		{"jobsXnightly", PatternUnstructured}, // the dot is literal
		{"lock:account:", "lock:*"},           // a placeholder needs a character
		{"lock:sku:1", "lock:*"},
		{"cache:user:1", "cache:*"},
		{"plainkey", PatternUnstructured},
		{"{acct:1}:lock", PatternUnstructured},
		{":x", PatternUnstructured},
	}
	for _, tt := range tests {
		if got := p.Match(contracts.LockKey(tt.key)); got != tt.want {
			t.Errorf("Match(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}

func TestPatternsGeneralizedAreBounded(t *testing.T) {
	p := NewPatterns(3)
	seen := map[string]bool{}
	for i := range 100 {
		seen[p.Match(contracts.LockKey(fmt.Sprintf("svc%d:lock:1", i)))] = true
	}
	if len(seen) != 4 || !seen[PatternOther] {
		t.Fatalf("labels %v: want 3 generalized values and %q", seen, PatternOther)
	}
	// Values seen before the limit keep their own label.
	if got := p.Match("svc0:lock:9"); got != "svc0:*" {
		t.Fatalf("got %q", got)
	}
	// A new mapping does not forget them either.
	if err := p.SetMappings(mappings("svc1:lock:{id}")); err != nil {
		t.Fatal(err)
	}
	if got := p.Match("svc1:lock:9"); got != "svc1:lock:{id}" {
		t.Fatalf("got %q", got)
	}
	if got := p.Match("svc2:lock:9"); got != "svc2:*" {
		t.Fatalf("got %q", got)
	}
}

func TestPatternsRejectEmpty(t *testing.T) {
	if err := NewPatterns(0).SetMappings(mappings("")); err == nil {
		t.Fatal("empty pattern accepted")
	}
}
