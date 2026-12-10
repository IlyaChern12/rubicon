//go:build integration

package s3store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3test"
)

var srv *s3test.Server

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	srv, err = s3test.Start(ctx)
	if err != nil {
		log.Fatal(err)
	}
	code := m.Run()
	if err := srv.Terminate(ctx); err != nil {
		log.Print(err)
	}
	os.Exit(code)
}

// TestConditionalWriteSupported records what ADR 0013 relies on: the pinned
// MinIO honors If-None-Match: * on plain and versioned buckets, including
// concurrent writers of one key.
func TestConditionalWriteSupported(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		t.Run(fmt.Sprintf("versioned=%v", versioned), func(t *testing.T) {
			bucket := srv.NewBucket(t, versioned)
			st := srv.Store(t, bucket, s3store.ConditionalAuto)
			if st.Mode() != s3store.ConditionalHeader {
				t.Fatalf("probe picked %s, want header", st.Mode())
			}
			ctx := t.Context()
			created, err := st.PutIfAbsent(ctx, "k", []byte("first"), "text/plain")
			if err != nil || !created {
				t.Fatalf("first put: created %v, err %v", created, err)
			}
			created, err = st.PutIfAbsent(ctx, "k", []byte("second"), "text/plain")
			if err != nil || created {
				t.Fatalf("second put: created %v, err %v", created, err)
			}
			got, err := st.Get(ctx, "k")
			if err != nil || string(got) != "first" {
				t.Fatalf("get = %q, %v", got, err)
			}

			var wins atomic.Int32
			var wg sync.WaitGroup
			for i := range 16 {
				wg.Go(func() {
					created, err := st.PutIfAbsent(ctx, "race", []byte{byte(i)}, "application/octet-stream")
					if err != nil {
						t.Errorf("writer %d: %v", i, err)
					}
					if created {
						wins.Add(1)
					}
				})
			}
			wg.Wait()
			if wins.Load() != 1 {
				t.Fatalf("%d writers created the object", wins.Load())
			}
		})
	}
}

func TestStatMode(t *testing.T) {
	bucket := srv.NewBucket(t, true)
	st := srv.Store(t, bucket, s3store.ConditionalStat)
	ctx := t.Context()
	body := bytes.Repeat([]byte("x"), 1024)
	for i, want := range []bool{true, false} {
		created, err := st.PutIfAbsent(ctx, "a/b.jsonl.zst", body, "application/zstd")
		if err != nil || created != want {
			t.Fatalf("put %d: created %v, err %v", i, created, err)
		}
	}
	if _, err := st.Get(ctx, "a/missing"); !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	keys, err := st.List(ctx, "a/", "", 0)
	if err != nil || len(keys) != 1 {
		t.Fatalf("list = %v, %v", keys, err)
	}
}

func TestInitMissingBucket(t *testing.T) {
	cfg := srv.Config("no-such-bucket")
	st, err := s3store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Init(t.Context()); err == nil {
		t.Fatal("expected error for a missing bucket")
	}
}
