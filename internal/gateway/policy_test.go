package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func TestPatternRegexp(t *testing.T) {
	tests := []struct {
		pattern, key string
		match        bool
	}{
		{"lock:account:{id}", "lock:account:42", true},
		{"lock:account:{id}", "lock:account:", false},
		{"lock:account:{id}", "xlock:account:42", false},
		{"lock:{tenant}:sku:{sku}", "lock:t1:sku:a", true},
		{"lock.a+b:{x}", "lock.a+b:1", true},
		{"lock.a+b:{x}", "lockXaab:1", false},
		{"plain", "plain", true},
		{"{whole}", "anything", true},
	}
	for _, tt := range tests {
		re, err := PatternRegexp(tt.pattern)
		if err != nil {
			t.Fatal(err)
		}
		if got := re.MatchString(tt.key); got != tt.match {
			t.Errorf("%s ~ %s = %v, want %v", tt.key, tt.pattern, got, tt.match)
		}
	}
}

func TestPolicyRefresh(t *testing.T) {
	db := &fakeDB{results: []*fakeRows{
		{rows: [][]any{
			{int64(7), "public.accounts", "protect", "lock:public.accounts:{id}"},
			{int64(7), "public.Orders", "observe", "lock:public.Orders:{id}"},
		}},
		{rows: [][]any{
			{int64(7), "public.accounts", "protect", "lock:public.accounts:{id}"},
			{int64(7), "public.Orders", "observe", "lock:public.Orders:{id}"},
		}},
		{rows: [][]any{{int64(8), nil, nil, nil}}},
	}}
	p := NewPolicy(db)
	if _, ok := p.TableMode("public.accounts"); ok || p.Version() != 0 {
		t.Fatal("empty before the first refresh")
	}
	ctx := context.Background()
	changed, err := p.Refresh(ctx)
	if err != nil || !changed {
		t.Fatalf("first refresh: %v %v", changed, err)
	}
	if m, ok := p.TableMode("public.accounts"); !ok || m != contracts.ModeProtect {
		t.Fatalf("accounts: %q %v", m, ok)
	}
	if m, ok := p.TableMode("PUBLIC.ORDERS"); !ok || m != contracts.ModeObserve {
		t.Fatalf("orders: %q %v", m, ok)
	}
	if p.Version() != 7 || p.Tables() != 2 {
		t.Fatalf("version %d tables %d", p.Version(), p.Tables())
	}
	if changed, err := p.Refresh(ctx); err != nil || changed {
		t.Fatalf("same content: changed=%v err=%v", changed, err)
	}
	// An active version without mappings protects nothing.
	if changed, err := p.Refresh(ctx); err != nil || !changed || p.Tables() != 0 || p.Version() != 8 {
		t.Fatalf("empty version: %v %v %d", changed, err, p.Tables())
	}
}

func TestPolicyRefreshErrors(t *testing.T) {
	ctx := context.Background()
	p := NewPolicy(&fakeDB{err: errors.New("down")})
	if _, err := p.Refresh(ctx); err == nil {
		t.Fatal("query error must surface")
	}
	p = NewPolicy(&fakeDB{results: []*fakeRows{{rows: [][]any{{int64(1), "t", "protect", "lock:t:{id}"}}, scanErr: errors.New("bad")}}})
	if _, err := p.Refresh(ctx); err == nil {
		t.Fatal("scan error must surface")
	}
	p = NewPolicy(&fakeDB{results: []*fakeRows{{err: errors.New("broken")}}})
	if _, err := p.Refresh(ctx); err == nil {
		t.Fatal("rows error must surface")
	}
	if p.Tables() != 0 {
		t.Fatal("failed refresh keeps the previous policy")
	}
}

func TestTTLCache(t *testing.T) {
	db := &fakeDB{results: []*fakeRows{{rows: [][]any{
		{"lock:{any}", int64(5000)},
		{"lock:account:{id}", int64(41000)},
		{"lock:account:vip:{id}", int64(90000)},
	}}}}
	c := NewTTLCache(db)
	if _, ok := c.Recommend("lock:account:1"); ok {
		t.Fatal("empty cache recommends nothing")
	}
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		key  contracts.LockKey
		want time.Duration
		ok   bool
	}{
		{"lock:account:vip:7", 90 * time.Second, true},
		{"lock:account:7", 41 * time.Second, true},
		{"lock:sku:1", 5 * time.Second, true},
		{"other", 0, false},
	}
	for _, tt := range tests {
		got, ok := c.Recommend(tt.key)
		if got != tt.want || ok != tt.ok {
			t.Errorf("Recommend(%s) = %s %v, want %s %v", tt.key, got, ok, tt.want, tt.ok)
		}
	}
	if c.Len() != 3 {
		t.Fatalf("len = %d", c.Len())
	}
}

func TestTTLCacheErrors(t *testing.T) {
	ctx := context.Background()
	for _, db := range []*fakeDB{
		{err: errors.New("down")},
		{results: []*fakeRows{{rows: [][]any{{"p", int64(1)}}, scanErr: errors.New("bad")}}},
		{results: []*fakeRows{{err: errors.New("broken")}}},
	} {
		if err := NewTTLCache(db).Refresh(ctx); err == nil {
			t.Fatal("error must surface")
		}
	}
}
