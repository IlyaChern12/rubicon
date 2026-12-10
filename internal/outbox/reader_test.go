package outbox

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

// putBatch stores records the way the exporter does.
func putBatch(t *testing.T, st *s3store.Memory, recs []Record) {
	t.Helper()
	plain, err := EncodeBatch(recs)
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := s3store.Compress(plain)
	st.Put(BatchKey(DefaultPrefix, uuid.MustParse(recs[0].ID), uuid.MustParse(recs[len(recs)-1].ID)), obj)
}

func recAt(ts time.Time, typ, key string) Record {
	id, err := uuid.NewV7()
	if err != nil {
		panic(err)
	}
	// Put the event time into the UUIDv7 so the key hour follows ts.
	ms := ts.UnixMilli()
	for i := 5; i >= 0; i-- {
		id[i] = byte(ms)
		ms >>= 8
	}
	return Record{ID: id.String(), TS: ts.UTC().Format(time.RFC3339Nano), Type: typ, GatewayID: "gw", LockKey: key}
}

func TestExportRange(t *testing.T) {
	ctx := context.Background()
	st := s3store.NewMemory()
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	putBatch(t, st, []Record{recAt(base.Add(-3*time.Hour), "lock_acquired", "k1")})
	// Starts before the range and reaches into it.
	putBatch(t, st, []Record{recAt(base.Add(-30*time.Minute), "lock_acquired", "k1"), recAt(base.Add(10*time.Minute), "lock_released", "k1")})
	putBatch(t, st, []Record{recAt(base.Add(65*time.Minute), "lock_acquired", "k2"), recAt(base.Add(70*time.Minute), "fail_closed", "")})
	putBatch(t, st, []Record{recAt(base.Add(5*time.Hour), "lock_acquired", "k1")})
	st.Put(DefaultPrefix+"2026/12/09/10/readme.txt", []byte("x"))

	tests := []struct {
		name string
		f    Filter
		want int
	}{
		{"all", Filter{}, 3},
		{"by type", Filter{Type: "lock_acquired"}, 1},
		{"by key", Filter{LockKey: "k1"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			n, err := ExportRange(ctx, st, "", base, base.Add(2*time.Hour), time.Hour, tt.f, &buf)
			if err != nil {
				t.Fatal(err)
			}
			if n != tt.want || strings.Count(buf.String(), "\n") != tt.want {
				t.Fatalf("n = %d, want %d:\n%s", n, tt.want, buf.String())
			}
		})
	}

	var buf bytes.Buffer
	if n, _ := ExportRange(ctx, st, "", base, base.Add(2*time.Hour), 0, Filter{}, &buf); n != 2 {
		t.Fatalf("without lookback n = %d, want 2", n)
	}

	st.Put(DefaultPrefix+"2026/12/09/11/broken.jsonl.zst", []byte("garbage"))
	if _, err := ExportRange(ctx, st, "", base, base.Add(2*time.Hour), time.Hour, Filter{}, &buf); err == nil {
		t.Fatal("expected error for a broken object")
	}
	failing := &failingBucket{Memory: st}
	if _, err := ExportRange(ctx, failing, "", base, base.Add(time.Hour), 0, Filter{}, &buf); err == nil {
		t.Fatal("expected list error")
	}
}

type failingBucket struct{ *s3store.Memory }

func (failingBucket) List(context.Context, string, string, int) ([]string, error) {
	return nil, errors.New("list failed")
}
