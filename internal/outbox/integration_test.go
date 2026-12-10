//go:build integration

package outbox_test

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
	"github.com/IlyaChern12/rubicon/internal/outbox"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3test"
	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

const rolePassword = "test"

var (
	pg    *fencetest.Server
	minio *s3test.Server
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	if pg, err = fencetest.Start(ctx); err != nil {
		log.Fatal(err)
	}
	if minio, err = s3test.Start(ctx); err != nil {
		_ = pg.Terminate(ctx)
		log.Fatal(err)
	}
	for _, r := range []string{contracts.RoleExporter, contracts.RoleGateway, contracts.RoleAuditor, "app_billing"} {
		if err := pg.SetLogin(ctx, r, rolePassword); err != nil {
			log.Fatal(err)
		}
	}
	code := m.Run()
	_ = minio.Terminate(ctx)
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

type env struct {
	db     *fencetest.Database
	bucket string
	store  *s3store.Store
}

func newEnv(t *testing.T) *env {
	t.Helper()
	bucket := minio.NewBucket(t, true)
	return &env{db: pg.NewDatabase(t), bucket: bucket, store: minio.Store(t, bucket, s3store.ConditionalAuto)}
}

func (e *env) exporterPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return e.db.Connect(t, contracts.RoleExporter, rolePassword)
}

func (e *env) newExporter(t *testing.T, st s3store.ObjectStore, batch int) *outbox.Exporter {
	t.Helper()
	exp, err := outbox.NewExporter(outbox.NewPGQueue(e.exporterPool(t)), st, outbox.Config{BatchSize: batch}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return exp
}

func (e *env) insertEvents(t *testing.T, n int) {
	t.Helper()
	_, err := e.db.Admin.Exec(t.Context(), `
		INSERT INTO fence.outbox_event (type, gateway_id, client_id, lock_key, epoch, details)
		SELECT 'lock_acquired', 'gw-' || (i % 3), 'pod-' || (i % 7), 'lock:account:' || i, '1:' || i,
		       jsonb_build_object('i', i, 'ttl_ms', 30000)
		  FROM generate_series(1, $1) i`, n)
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) pending(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := e.db.Admin.QueryRow(t.Context(), "SELECT count(*) FROM fence.outbox_event WHERE exported_at IS NULL").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// exportedOnce checks that every outbox row is in exactly one object.
func (e *env) exportedOnce(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	if n := e.pending(t); n != 0 {
		t.Fatalf("%d events not exported", n)
	}
	keys, err := e.store.List(ctx, outbox.DefaultPrefix, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, k := range keys {
		obj, err := e.store.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := outbox.DecodeBatch(obj)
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
	rows, err := e.db.Admin.Query(ctx, "SELECT id::text FROM fence.outbox_event")
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			t.Fatalf("event %s is not in any object", id)
		}
	}
	if len(seen) != len(ids) {
		t.Fatalf("%d events in objects, %d in the outbox", len(seen), len(ids))
	}
}

func drain(t *testing.T, exp *outbox.Exporter) {
	t.Helper()
	for {
		n, err := exp.ExportOnce(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func TestFR09_TwoReplicasExportOnce(t *testing.T) {
	e := newEnv(t)
	e.insertEvents(t, 3000)
	var wg sync.WaitGroup
	for range 2 {
		exp := e.newExporter(t, e.store, 64)
		wg.Go(func() {
			for {
				n, err := exp.ExportOnce(t.Context())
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
	e.exportedOnce(t)
}

// replyLost stores the object and then fails, like a crash between the PUT
// and the COMMIT.
type replyLost struct {
	s3store.ObjectStore
	left atomic.Int32
}

var errCrash = errors.New("exporter crashed")

func (r *replyLost) PutIfAbsent(ctx context.Context, key string, body []byte, ct string) (bool, error) {
	created, err := r.ObjectStore.PutIfAbsent(ctx, key, body, ct)
	if err == nil && r.left.Add(-1) >= 0 {
		return false, errCrash
	}
	return created, err
}

func TestFR09_CrashBetweenPutAndCommit(t *testing.T) {
	e := newEnv(t)
	e.insertEvents(t, 100)
	crashing := &replyLost{ObjectStore: e.store}
	crashing.left.Store(3)
	exp := e.newExporter(t, crashing, 10)
	for range 3 {
		if _, err := exp.ExportOnce(t.Context()); !errors.Is(err, errCrash) {
			t.Fatalf("err = %v", err)
		}
	}
	// More events and a new batch from another replica arrive before the
	// abandoned batches are finished.
	e.insertEvents(t, 25)
	other := e.newExporter(t, e.store, 10)
	drain(t, other)
	if n := e.pending(t); n != 30 {
		t.Fatalf("%d events pending, want the 30 of the abandoned batches", n)
	}
	if n, err := other.Recover(t.Context()); err != nil || n != 30 {
		t.Fatalf("recovered %d, err %v", n, err)
	}
	e.exportedOnce(t)
}

func TestFR09_RecoverAfterCrash(t *testing.T) {
	e := newEnv(t)
	e.insertEvents(t, 50)
	crashing := &replyLost{ObjectStore: e.store}
	crashing.left.Store(1)
	exp := e.newExporter(t, crashing, 20)
	if _, err := exp.ExportOnce(t.Context()); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v", err)
	}
	n, err := e.newExporter(t, e.store, 20).Recover(t.Context())
	if err != nil || n != 20 {
		t.Fatalf("recovered %d, err %v", n, err)
	}
	drain(t, exp)
	e.exportedOnce(t)
}

// switchProxy forwards TCP to target while up; when down it refuses new
// connections and cuts the open ones.
type switchProxy struct {
	ln     net.Listener
	target string
	up     atomic.Bool
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
}

func newSwitchProxy(t *testing.T, target string) *switchProxy {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &switchProxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	p.up.Store(true)
	t.Cleanup(func() { _ = ln.Close(); p.cut() })
	go p.serve()
	return p
}

func (p *switchProxy) addr() string { return p.ln.Addr().String() }

func (p *switchProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		if !p.up.Load() {
			_ = c.Close()
			continue
		}
		go p.pipe(c)
	}
}

func (p *switchProxy) pipe(c net.Conn) {
	var d net.Dialer
	u, err := d.DialContext(context.Background(), "tcp", p.target)
	if err != nil {
		_ = c.Close()
		return
	}
	p.mu.Lock()
	p.conns[c], p.conns[u] = struct{}{}, struct{}{}
	p.mu.Unlock()
	go func() { _, _ = io.Copy(u, c); _ = u.Close() }()
	_, _ = io.Copy(c, u)
	_ = c.Close()
}

func (p *switchProxy) set(up bool) {
	p.up.Store(up)
	if !up {
		p.cut()
	}
}

func (p *switchProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
	}
	clear(p.conns)
}

func TestFR09_S3Unavailable(t *testing.T) {
	e := newEnv(t)
	proxy := newSwitchProxy(t, minio.Endpoint)
	cfg := minio.Config(e.bucket)
	cfg.Endpoint = proxy.addr()
	cfg.Conditional = s3store.ConditionalHeader
	st, err := s3store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	exp := e.newExporter(t, st, 50)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- exp.Run(ctx, outbox.RunConfig{
			Loop:            outbox.LoopConfig{PollInterval: 20 * time.Millisecond, MinBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, StepTimeout: 5 * time.Second},
			RecoverInterval: 100 * time.Millisecond,
			LagInterval:     50 * time.Millisecond,
		})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	proxy.set(false)
	e.insertEvents(t, 400)
	time.Sleep(time.Second)
	if n := e.pending(t); n != 400 {
		t.Fatalf("%d events pending while S3 is down, want 400", n)
	}
	lag, err := exp.UpdateLag(t.Context())
	if err != nil || lag < 500*time.Millisecond {
		t.Fatalf("lag = %s, %v", lag, err)
	}

	proxy.set(true)
	deadline := time.Now().Add(30 * time.Second)
	for e.pending(t) > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	e.exportedOnce(t)
}

// TestFR09_BeforeImageLinked runs a real protected write and checks that
// its write_accepted record points at the before-image object.
func TestFR09_BeforeImageLinked(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	if _, err := e.db.Admin.Exec(ctx, `
		CREATE TABLE accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
		GRANT SELECT, INSERT, UPDATE, DELETE ON accounts TO app_billing;
		INSERT INTO accounts VALUES (1, 100);`); err != nil {
		t.Fatal(err)
	}
	mappings := []contracts.Mapping{{
		Name: "account", LockKeyPattern: "lock:account:{id}", Mode: contracts.ModeProtect, LockStrategy: contracts.LockStrategyRow,
		Tables: []contracts.TableMapping{{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"}},
	}}
	if _, err := fenceschema.PublishMappings(ctx, e.db.Admin, "test", "", mappings); err != nil {
		t.Fatal(err)
	}
	app := e.db.Connect(t, "app_billing", rolePassword)
	err := pgx.BeginFunc(ctx, app, func(tx pgx.Tx) error {
		if err := fencetest.Enter(ctx, tx, "pod-a", map[string]string{"lock:account:1": "1:1"}, "gw-test"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE accounts SET balance = 70 WHERE id = 1")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	pool := e.exporterPool(t)
	images := snapshot.NewExporter(pool, e.store, snapshot.Config{})
	if n, err := images.ExportOnce(ctx); err != nil || n != 1 {
		t.Fatalf("images: %d, %v", n, err)
	}
	drain(t, e.newExporter(t, e.store, 100))
	e.exportedOnce(t)

	keys, _ := e.store.List(ctx, outbox.DefaultPrefix, "", 0)
	var link string
	for _, k := range keys {
		obj, _ := e.store.Get(ctx, k)
		recs, _ := outbox.DecodeBatch(obj)
		for _, r := range recs {
			if r.Type != string(contracts.EventWriteAccepted) {
				continue
			}
			ev, err := r.Event()
			if err != nil {
				t.Fatal(err)
			}
			link, _ = ev.Details[outbox.DetailBeforeImage].(string)
		}
	}
	if link == "" {
		t.Fatal("no write_accepted record with a before-image link")
	}
	obj, err := e.store.Get(ctx, link)
	if err != nil {
		t.Fatalf("linked object %s: %v", link, err)
	}
	im, err := snapshot.Decode(obj)
	if err != nil {
		t.Fatal(err)
	}
	if im.ClientID != "pod-a" || im.Epoch != "1:1" || string(im.Row) != `{"id":1,"balance":100}` {
		t.Fatalf("before-image %+v", im)
	}
}

func TestExporterRoleCannotTouchEvents(t *testing.T) {
	e := newEnv(t)
	e.insertEvents(t, 1)
	pool := e.exporterPool(t)
	for _, stmt := range []string{
		"UPDATE fence.outbox_event SET details = '{}'",
		"DELETE FROM fence.outbox_event",
		"INSERT INTO fence.outbox_event (type, gateway_id) VALUES ('lock_acquired', 'x')",
	} {
		if _, err := pool.Exec(t.Context(), stmt); err == nil {
			t.Errorf("%s: expected permission error", stmt)
		}
	}
}
