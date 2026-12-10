package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

func TestObjectKey(t *testing.T) {
	tests := []struct {
		table, key, epoch, want string
	}{
		{"public.accounts", "lock:account:42", "3:8", "before-images/public.accounts/lock:account:42/3:8.json.zst"},
		{"public.orders", "lock/with/slashes", "1:1", "before-images/public.orders/lock%2Fwith%2Fslashes/1:1.json.zst"},
		{"public.inventory", "lock:sku:{a b}", "2:10", "before-images/public.inventory/lock:sku:%7Ba%20b%7D/2:10.json.zst"},
	}
	for _, tt := range tests {
		if got := ObjectKey(DefaultPrefix, tt.table, tt.key, tt.epoch); got != tt.want {
			t.Errorf("ObjectKey(%s, %s, %s) = %s, want %s", tt.table, tt.key, tt.epoch, got, tt.want)
		}
	}
}

func TestEncodeDecode(t *testing.T) {
	im := Image{
		Table: "public.accounts", LockKey: "lock:account:1", Epoch: "1:2", ClientID: "a", Operation: "UPDATE",
		TS: "2026-12-09T10:00:00Z", Row: json.RawMessage(`{"id": 1, "balance": 100}`),
	}
	a, err := im.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(a), `"row":{"id":1,"balance":100}`) {
		t.Fatalf("row is not compacted: %s", a)
	}
	b, _ := im.Encode()
	if !bytes.Equal(a, b) {
		t.Fatal("encoding is not deterministic")
	}
	obj, _ := s3store.Compress(a)
	got, err := Decode(obj)
	if err != nil {
		t.Fatal(err)
	}
	if got.Table != im.Table || string(got.Row) != `{"id":1,"balance":100}` {
		t.Fatalf("decoded %+v", got)
	}

	ins := Image{Table: "t", LockKey: "k", Epoch: "1:1", Operation: "INSERT"}
	enc, err := ins.Encode()
	if err != nil || !strings.Contains(string(enc), `"row":null`) {
		t.Fatalf("insert image %s, %v", enc, err)
	}
	if _, err := (Image{Row: json.RawMessage(`{bad`)}).Encode(); err == nil {
		t.Fatal("expected error for a bad row")
	}
	if _, err := Decode([]byte("garbage")); err == nil {
		t.Fatal("expected error for garbage")
	}
	obj, _ = s3store.Compress([]byte("[1]"))
	if _, err := Decode(obj); err == nil {
		t.Fatal("expected error for a non-object")
	}
}

// fakeTx serves the two statements of ExportOnce from memory.
type fakeTx struct {
	pgx.Tx
	images    []fakeImage
	queryErr  error
	execErr   error
	marked    []int64
	committed bool
}

type fakeImage struct {
	id  int64
	im  Image
	row []byte
}

func (f *fakeTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return &fakeRows{images: f.images, i: -1}, nil
}

func (f *fakeTx) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	ids, ok := args[0].([]int64)
	if !ok {
		return pgconn.CommandTag{}, errors.New("unexpected argument")
	}
	f.marked = append(f.marked, ids...)
	return pgconn.NewCommandTag("UPDATE"), nil
}

func (f *fakeTx) Commit(context.Context) error   { f.committed = true; return nil }
func (f *fakeTx) Rollback(context.Context) error { return nil }

type fakeRows struct {
	pgx.Rows
	images []fakeImage
	i      int
}

func (r *fakeRows) Next() bool { r.i++; return r.i < len(r.images) }
func (r *fakeRows) Err() error { return nil }
func (r *fakeRows) Close()     {}

func (r *fakeRows) Scan(dest ...any) error {
	x := r.images[r.i]
	id, ok1 := dest[0].(*int64)
	ts, ok2 := dest[1].(*time.Time)
	row, ok3 := dest[7].(*[]byte)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("unexpected scan destinations")
	}
	*id, *ts, *row = x.id, time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), x.row
	for i, v := range []string{x.im.Table, x.im.LockKey, x.im.Epoch, x.im.ClientID, x.im.Operation} {
		p, ok := dest[2+i].(*string)
		if !ok {
			return fmt.Errorf("destination %d is %T", 2+i, dest[2+i])
		}
		*p = v
	}
	return nil
}

type fakeDB struct {
	tx  *fakeTx
	err error
}

func (d fakeDB) Begin(context.Context) (pgx.Tx, error) { return d.tx, d.err }

func twoImages() []fakeImage {
	return []fakeImage{
		{1, Image{Table: "public.accounts", LockKey: "lock:account:1", Epoch: "1:1", ClientID: "a", Operation: "UPDATE"}, []byte(`{"id": 1}`)},
		{2, Image{Table: "public.orders", LockKey: "lock:account:1", Epoch: "1:1", ClientID: "a", Operation: "INSERT"}, nil},
	}
}

func TestExportOnce(t *testing.T) {
	ctx := context.Background()
	tx := &fakeTx{images: twoImages()}
	st := s3store.NewMemory()
	e := NewExporter(fakeDB{tx: tx}, st, Config{})
	n, err := e.ExportOnce(ctx)
	if err != nil || n != 2 {
		t.Fatalf("n %d, err %v", n, err)
	}
	if !tx.committed || len(tx.marked) != 2 {
		t.Fatalf("committed %v, marked %v", tx.committed, tx.marked)
	}
	obj, err := st.Get(ctx, ObjectKey(DefaultPrefix, "public.accounts", "lock:account:1", "1:1"))
	if err != nil {
		t.Fatal(err)
	}
	im, err := Decode(obj)
	if err != nil || im.TS != "2026-12-09T10:00:00Z" || string(im.Row) != `{"id":1}` {
		t.Fatalf("image %+v, %v", im, err)
	}

	// The same rows again, as after a crash before the commit: the objects
	// are found in place and nothing is written.
	tx2 := &fakeTx{images: twoImages()}
	n, err = NewExporter(fakeDB{tx: tx2}, st, Config{}).ExportOnce(ctx)
	if err != nil || n != 2 || st.Puts() != 2 {
		t.Fatalf("retry: n %d, err %v, puts %d", n, err, st.Puts())
	}

	n, err = NewExporter(fakeDB{tx: &fakeTx{}}, st, Config{}).ExportOnce(ctx)
	if err != nil || n != 0 {
		t.Fatalf("empty: n %d, err %v", n, err)
	}
}

func TestExportOnceErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	failing := s3store.NewMemory()
	failing.BeforePut = func(string) error { return boom }
	tests := []struct {
		name  string
		db    fakeDB
		store s3store.ObjectStore
	}{
		{"begin", fakeDB{err: boom}, s3store.NewMemory()},
		{"query", fakeDB{tx: &fakeTx{queryErr: boom}}, s3store.NewMemory()},
		{"mark", fakeDB{tx: &fakeTx{images: twoImages(), execErr: boom}}, s3store.NewMemory()},
		{"upload", fakeDB{tx: &fakeTx{images: twoImages()}}, failing},
		{"bad row", fakeDB{tx: &fakeTx{images: []fakeImage{{1, Image{Table: "t"}, []byte("{bad")}}}}, s3store.NewMemory()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewExporter(tt.db, tt.store, Config{BatchSize: 5}).ExportOnce(ctx); err == nil {
				t.Fatal("expected error")
			}
			if tt.db.tx != nil && tt.db.tx.committed {
				t.Fatal("must not commit after an error")
			}
		})
	}
}
