package outbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

// memQueue follows the claim and finish rules of PGQueue in memory.
type memQueue struct {
	mu       sync.Mutex
	rows     []Row
	batch    map[uuid.UUID]string
	exported map[uuid.UUID]bool
	held     map[string]bool
}

func newMemQueue(n int) *memQueue {
	q := &memQueue{batch: map[uuid.UUID]string{}, exported: map[uuid.UUID]bool{}, held: map[string]bool{}}
	q.add(n)
	return q
}

func (q *memQueue) add(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range n {
		id := uuid.Must(uuid.NewV7())
		q.rows = append(q.rows, Row{
			ID: id, TS: time.Now().Add(-time.Minute), Type: "lock_acquired", GatewayID: "gw-1",
			LockKey: fmt.Sprintf("lock:account:%d", i), Epoch: fmt.Sprintf("1:%d", i+1),
			Details: []byte(`{"n": 1}`),
		})
	}
}

func (q *memQueue) Claim(_ context.Context, n int, name func(first, last uuid.UUID) string) (string, int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var ids []uuid.UUID
	for i := range q.rows {
		id := q.rows[i].ID
		if len(ids) == n {
			break
		}
		if !q.exported[id] && q.batch[id] == "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", 0, nil
	}
	key := name(ids[0], ids[len(ids)-1])
	for _, id := range ids {
		q.batch[id] = key
	}
	return key, len(ids), nil
}

func (q *memQueue) Finish(ctx context.Context, batch string, upload func(context.Context, []Row) error) (int, error) {
	q.mu.Lock()
	if q.held[batch] {
		q.mu.Unlock()
		return 0, nil
	}
	var rows []Row
	for i := range q.rows {
		if id := q.rows[i].ID; q.batch[id] == batch && !q.exported[id] {
			rows = append(rows, q.rows[i])
		}
	}
	if len(rows) == 0 {
		q.mu.Unlock()
		return 0, nil
	}
	q.held[batch] = true
	q.mu.Unlock()

	err := upload(ctx, rows)

	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.held, batch)
	if err != nil {
		return 0, err
	}
	for i := range rows {
		q.exported[rows[i].ID] = true
	}
	return len(rows), nil
}

func (q *memQueue) Abandoned(_ context.Context, limit int) ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []string
	for i := range q.rows {
		id := q.rows[i].ID
		b := q.batch[id]
		if b != "" && !q.exported[id] && !slices.Contains(out, b) && len(out) < limit {
			out = append(out, b)
		}
	}
	return out, nil
}

func (q *memQueue) Lag(context.Context) (time.Duration, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.rows {
		if !q.exported[q.rows[i].ID] {
			return time.Since(q.rows[i].TS), nil
		}
	}
	return 0, nil
}

func (q *memQueue) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.rows) - len(q.exported)
}

// exportedOnce checks that every row of q is in exactly one object of st.
func exportedOnce(t *testing.T, q *memQueue, st *s3store.Memory) {
	t.Helper()
	ctx := context.Background()
	keys, err := st.List(ctx, DefaultPrefix, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, k := range keys {
		obj, err := st.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := DecodeBatch(obj)
		if err != nil {
			t.Fatal(err)
		}
		for i := range recs {
			id := recs[i].ID
			if prev, dup := seen[id]; dup {
				t.Fatalf("event %s is in %s and %s", id, prev, k)
			}
			seen[id] = k
		}
	}
	for i := range q.rows {
		if _, ok := seen[q.rows[i].ID.String()]; !ok {
			t.Fatalf("event %s was not exported", q.rows[i].ID)
		}
	}
	if len(seen) != len(q.rows) {
		t.Fatalf("%d events exported, %d in the outbox", len(seen), len(q.rows))
	}
}

func newTestExporter(t *testing.T, q Queue, st s3store.ObjectStore, batch int) *Exporter {
	t.Helper()
	e, err := NewExporter(q, st, Config{BatchSize: batch}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func drain(t *testing.T, e *Exporter) {
	t.Helper()
	for {
		n, err := e.ExportOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func TestExportOnce(t *testing.T) {
	q := newMemQueue(25)
	st := s3store.NewMemory()
	e := newTestExporter(t, q, st, 10)
	drain(t, e)
	if st.Puts() != 3 {
		t.Fatalf("%d objects, want 3", st.Puts())
	}
	exportedOnce(t, q, st)
	if lag, err := e.UpdateLag(context.Background()); err != nil || lag != 0 {
		t.Fatalf("lag after export = %s, %v", lag, err)
	}
}

// The reply to a PUT is lost: the object is there, the rows are not marked.
// Recover must mark them without writing anything new.
func TestRecoverAfterLostReply(t *testing.T) {
	q := newMemQueue(10)
	st := s3store.NewMemory()
	lost := errors.New("connection reset")
	st.AfterPut = func(string) error { return lost }
	e := newTestExporter(t, q, st, 4)

	n, err := e.ExportOnce(context.Background())
	if !errors.Is(err, lost) || n != 4 {
		t.Fatalf("first batch: n %d, err %v", n, err)
	}
	if q.pending() != 10 {
		t.Fatalf("pending = %d", q.pending())
	}
	if lag, _ := e.UpdateLag(context.Background()); lag < time.Minute {
		t.Fatalf("lag = %s", lag)
	}
	// New events and another replica's batch meanwhile must not change the
	// abandoned batch.
	q.add(3)
	other := newTestExporter(t, q, s3store.NewMemory(), 2)
	if _, _, err := other.queue.Claim(context.Background(), 2, func(f, l uuid.UUID) string { return BatchKey("other/", f, l) }); err != nil {
		t.Fatal(err)
	}

	st.AfterPut = nil
	got, err := e.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The other replica's batch is abandoned as well and gets its object.
	if got != 6 {
		t.Fatalf("recovered %d events, want 6", got)
	}
	if st.Puts() != 2 {
		t.Fatalf("puts = %d, the retried batch must not be written again", st.Puts())
	}
	if again, err := e.Recover(context.Background()); err != nil || again != 0 {
		t.Fatalf("second recover: %d, %v", again, err)
	}
}

func TestTwoExportersDoNotDuplicate(t *testing.T) {
	q := newMemQueue(500)
	st := s3store.NewMemory()
	var wg sync.WaitGroup
	for range 2 {
		e := newTestExporter(t, q, st, 7)
		wg.Go(func() {
			for {
				n, err := e.ExportOnce(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				if n == 0 {
					return
				}
			}
		})
	}
	wg.Wait()
	exportedOnce(t, q, st)
}

func TestExportContentMismatch(t *testing.T) {
	q := newMemQueue(3)
	st := s3store.NewMemory()
	e := newTestExporter(t, q, st, 10)
	st.BeforePut = func(key string) error {
		st.Put(key, []byte("foreign"))
		return nil
	}
	if _, err := e.ExportOnce(context.Background()); !errors.Is(err, s3store.ErrContentMismatch) {
		t.Fatalf("err = %v", err)
	}
	if q.pending() != 3 {
		t.Fatal("rows must stay pending after a mismatch")
	}
}

func TestBeforeImageReference(t *testing.T) {
	q := newMemQueue(0)
	q.rows = append(q.rows,
		Row{
			ID: uuid.Must(uuid.NewV7()), TS: time.Now(), Type: "write_accepted", GatewayID: "gw", ClientID: "a",
			LockKey: "lock:account:1", Epoch: "1:5", Table: "public.accounts", Mode: "protect",
			Details: []byte(`{"operation": "UPDATE"}`),
		},
		Row{
			ID: uuid.Must(uuid.NewV7()), TS: time.Now(), Type: "txn_entered", GatewayID: "gw",
			LockKey: "lock:account:1", Epoch: "1:5",
		},
	)
	st := s3store.NewMemory()
	drain(t, newTestExporter(t, q, st, 10))
	keys, _ := st.List(context.Background(), DefaultPrefix, "", 0)
	obj, _ := st.Get(context.Background(), keys[0])
	recs, err := DecodeBatch(obj)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"before_image":"` + snapshot.ObjectKey(snapshot.DefaultPrefix, "public.accounts", "lock:account:1", "1:5") + `","operation":"UPDATE"}`
	if string(recs[0].Details) != want {
		t.Fatalf("details = %s, want %s", recs[0].Details, want)
	}
	if recs[1].Details != nil {
		t.Fatalf("txn_entered details = %s", recs[1].Details)
	}
}

func TestBadDetailsFailBatch(t *testing.T) {
	q := newMemQueue(1)
	q.rows[0].Details = []byte(`"text"`)
	e := newTestExporter(t, q, s3store.NewMemory(), 10)
	if _, err := e.ExportOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "details") {
		t.Fatalf("err = %v", err)
	}
}

func TestRun(t *testing.T) {
	q := newMemQueue(40)
	st := s3store.NewMemory()
	e := newTestExporter(t, q, st, 8)
	// An abandoned batch from a previous run is finished as well.
	if _, _, err := q.Claim(context.Background(), 5, func(f, l uuid.UUID) string { return BatchKey(DefaultPrefix, f, l) }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- e.Run(ctx, RunConfig{
			Loop:            LoopConfig{PollInterval: 5 * time.Millisecond},
			RecoverInterval: 10 * time.Millisecond,
			LagInterval:     10 * time.Millisecond,
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for q.pending() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	exportedOnce(t, q, st)
}
