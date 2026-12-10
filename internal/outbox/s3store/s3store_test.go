package s3store

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestNewValidates(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"ok", Config{Endpoint: "localhost:9000", Bucket: "b"}, true},
		{"stat mode", Config{Endpoint: "localhost:9000", Bucket: "b", Conditional: ConditionalStat}, true},
		{"no endpoint", Config{Bucket: "b"}, false},
		{"no bucket", Config{Endpoint: "localhost:9000"}, false},
		{"scheme", Config{Endpoint: "http://localhost:9000", Bucket: "b"}, false},
		{"bad mode", Config{Endpoint: "localhost:9000", Bucket: "b", Conditional: "maybe"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := New(tt.cfg)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok %v", err, tt.ok)
			}
			if err == nil && tt.cfg.Conditional == "" && st.Mode() != ConditionalAuto {
				t.Fatalf("mode = %s", st.Mode())
			}
		})
	}
}

func TestPutOnce(t *testing.T) {
	ctx := context.Background()
	lost := errors.New("reply lost")
	tests := []struct {
		name        string
		prepare     func(m *Memory)
		body        string
		same        func([]byte) bool
		wantCreated bool
		wantErr     error
	}{
		{name: "new object", body: "a", wantCreated: true},
		{name: "same bytes already there", prepare: func(m *Memory) { m.Put("k", []byte("a")) }, body: "a"},
		{
			name:    "other bytes, same content",
			prepare: func(m *Memory) { m.Put("k", []byte("A")) },
			body:    "a",
			same:    func(b []byte) bool { return string(b) == "A" },
		},
		{name: "other content", prepare: func(m *Memory) { m.Put("k", []byte("b")) }, body: "a", wantErr: ErrContentMismatch},
		{name: "put fails", prepare: func(m *Memory) { m.BeforePut = func(string) error { return lost } }, body: "a", wantErr: lost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMemory()
			if tt.prepare != nil {
				tt.prepare(m)
			}
			created, err := PutOnce(ctx, m, "k", []byte(tt.body), "text/plain", tt.same)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if created != tt.wantCreated {
				t.Fatalf("created = %v, want %v", created, tt.wantCreated)
			}
		})
	}
}

func TestMemoryReplyLost(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	lost := errors.New("reply lost")
	m.AfterPut = func(string) error { return lost }
	if _, err := m.PutIfAbsent(ctx, "k", []byte("a"), ""); !errors.Is(err, lost) {
		t.Fatalf("err = %v", err)
	}
	m.AfterPut = nil
	created, err := PutOnce(ctx, m, "k", []byte("a"), "", nil)
	if err != nil || created {
		t.Fatalf("retry: created %v, err %v", created, err)
	}
	if m.Puts() != 1 {
		t.Fatalf("puts = %d", m.Puts())
	}
	if _, err := m.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	m.Put("p/2", nil)
	m.Put("p/1", nil)
	m.Put("q/1", nil)
	keys, err := m.List(ctx, "p/", "", 0)
	if err != nil || len(keys) != 2 || keys[0] != "p/1" {
		t.Fatalf("list = %v, %v", keys, err)
	}
	keys, _ = m.List(ctx, "p/", "p/1", 1)
	if len(keys) != 1 || keys[0] != "p/2" {
		t.Fatalf("list after = %v", keys)
	}
}

func TestCompressRoundTrip(t *testing.T) {
	plain := []byte(`{"id":"1"}` + "\n" + `{"id":"2"}` + "\n")
	a, err := Compress(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Compress(plain)
	if !bytes.Equal(a, b) {
		t.Fatal("compression is not deterministic")
	}
	got, err := Decompress(a, 1<<20)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("round trip = %q, %v", got, err)
	}
	if !SameDecoded(plain)(a) {
		t.Fatal("SameDecoded rejects the same content")
	}
	if SameDecoded([]byte("other"))(a) {
		t.Fatal("SameDecoded accepts other content")
	}
	if _, err := Decompress([]byte("not zstd"), 1<<20); err == nil {
		t.Fatal("expected error on garbage")
	}
}

func TestStoreAgainstFake(t *testing.T) {
	tests := []struct {
		name     string
		ignore   bool
		mode     Conditional
		wantMode Conditional
	}{
		{"server honors If-None-Match", false, ConditionalAuto, ConditionalHeader},
		{"server ignores If-None-Match", true, ConditionalAuto, ConditionalStat},
		{"stat forced", false, ConditionalStat, ConditionalStat},
		{"header forced", false, ConditionalHeader, ConditionalHeader},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := newFakeS3(t, &fakeS3{bucket: "audit", ignoreConditional: tt.ignore})
			cfg.Conditional = tt.mode
			st, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Init(ctx); err != nil {
				t.Fatal(err)
			}
			if st.Mode() != tt.wantMode {
				t.Fatalf("mode = %s, want %s", st.Mode(), tt.wantMode)
			}
			for i, want := range []bool{true, false} {
				created, err := st.PutIfAbsent(ctx, "events/a.jsonl.zst", []byte("first"), ContentTypeZstd)
				if err != nil || created != want {
					t.Fatalf("put %d: created %v, err %v", i, created, err)
				}
			}
			got, err := st.Get(ctx, "events/a.jsonl.zst")
			if err != nil || string(got) != "first" {
				t.Fatalf("get = %q, %v", got, err)
			}
			if _, err := st.Get(ctx, "events/none"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("get missing: %v", err)
			}
			if _, err := st.PutIfAbsent(ctx, "events/b.jsonl.zst", []byte("b"), ContentTypeZstd); err != nil {
				t.Fatal(err)
			}
			keys, err := st.List(ctx, "events/", "", 0)
			if err != nil || len(keys) != 2 {
				t.Fatalf("list = %v, %v", keys, err)
			}
			keys, err = st.List(ctx, "events/", "", 1)
			if err != nil || len(keys) != 1 {
				t.Fatalf("list limit = %v, %v", keys, err)
			}
		})
	}
}

func TestStoreErrors(t *testing.T) {
	ctx := t.Context()
	fake := &fakeS3{bucket: "audit"}
	cfg := newFakeS3(t, fake)
	cfg.Bucket = "missing"
	st, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Init(ctx); err == nil {
		t.Fatal("expected error for a missing bucket")
	}

	cfg.Bucket = "audit"
	cfg.Conditional = ConditionalHeader
	cfg.MaxObjectSize = 4
	st, _ = New(cfg)
	if _, err := st.PutIfAbsent(ctx, "big", []byte("12345"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, "big"); err == nil {
		t.Fatal("expected size error")
	}
	fake.mu.Lock()
	fake.failPut = true
	fake.mu.Unlock()
	if _, err := st.PutIfAbsent(ctx, "k", []byte("x"), ""); err == nil {
		t.Fatal("expected put error")
	}
	cfg.Conditional = ConditionalAuto
	st, _ = New(cfg)
	if err := st.Init(ctx); err == nil {
		t.Fatal("probe must fail when PUT fails")
	}
	cfg.Conditional = ConditionalStat
	st, _ = New(cfg)
	if _, err := st.PutIfAbsent(ctx, "k", []byte("x"), ""); err == nil {
		t.Fatal("expected put error in stat mode")
	}
}
