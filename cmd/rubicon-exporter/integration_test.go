//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema/fencetest"
	"github.com/IlyaChern12/rubicon/internal/outbox"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3test"
)

// envChild makes the test binary run the exporter instead of the tests, so
// the tests can SIGKILL a real process. The child is configured through
// RUBICON_* variables only.
const envChild = "RUBICON_EXPORTER_TEST_CHILD"

const rolePassword = "test"

var (
	pg    *fencetest.Server
	minio *s3test.Server
)

func TestMain(m *testing.M) {
	if os.Getenv(envChild) == "1" {
		os.Exit(run(context.Background(), nil, os.Stdout, os.Stderr, os.LookupEnv))
	}
	ctx := context.Background()
	var err error
	if pg, err = fencetest.Start(ctx); err != nil {
		log.Fatal(err)
	}
	if minio, err = s3test.Start(ctx); err != nil {
		_ = pg.Terminate(ctx)
		log.Fatal(err)
	}
	if err := pg.SetLogin(ctx, contracts.RoleExporter, rolePassword); err != nil {
		log.Fatal(err)
	}
	code := m.Run()
	_ = minio.Terminate(ctx)
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

type stand struct {
	db     *fencetest.Database
	bucket string
	store  *s3store.Store
}

func newStand(t *testing.T, events int) *stand {
	t.Helper()
	s := &stand{db: pg.NewDatabase(t), bucket: minio.NewBucket(t, true)}
	s.store = minio.Store(t, s.bucket, s3store.ConditionalAuto)
	_, err := s.db.Admin.Exec(t.Context(), `
		INSERT INTO fence.outbox_event (type, gateway_id, client_id, lock_key, epoch, table_name, mode, details)
		SELECT (ARRAY['lock_acquired', 'txn_entered', 'write_accepted', 'lock_released'])[1 + i % 4],
		       'gw-' || (i % 2), 'pod-' || (i % 16), 'lock:account:' || (i % 1000), '1:' || i,
		       CASE WHEN i % 4 = 2 THEN 'public.accounts' END, 'protect',
		       jsonb_build_object('seq', i)
		  FROM generate_series(1, $1) i`, events)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *stand) childEnv(extra ...string) []string {
	env := append(os.Environ(),
		envChild+"=1",
		"RUBICON_OPS_ADDR=127.0.0.1:0",
		"RUBICON_PG_DSN="+s.db.DSN(contracts.RoleExporter, rolePassword),
		"RUBICON_S3_ENDPOINT="+minio.Endpoint,
		"RUBICON_S3_BUCKET="+s.bucket,
		"RUBICON_S3_ACCESS_KEY="+s3test.AccessKey,
		"RUBICON_S3_SECRET_KEY="+s3test.SecretKey,
		"RUBICON_POLL_INTERVAL=20ms",
		"RUBICON_RECOVER_INTERVAL=200ms",
		"RUBICON_LAG_INTERVAL=200ms",
		"RUBICON_MAX_BACKOFF=200ms",
		"RUBICON_SHUTDOWN_TIMEOUT=5s",
	)
	return append(env, extra...)
}

type child struct {
	cmd *exec.Cmd
	out *syncBuffer
}

func (s *stand) start(t *testing.T, extra ...string) *child {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	cmd.Env = s.childEnv(extra...)
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return &child{cmd: cmd, out: out}
}

func (s *stand) pending(t *testing.T) (pending, claimed int64) {
	t.Helper()
	err := s.db.Admin.QueryRow(t.Context(), `
		SELECT count(*), count(*) FILTER (WHERE batch IS NOT NULL)
		  FROM fence.outbox_event WHERE exported_at IS NULL`).Scan(&pending, &claimed)
	if err != nil {
		t.Fatal(err)
	}
	return pending, claimed
}

// verify checks that every event is in exactly one object and returns the
// number of objects and their total size.
func (s *stand) verify(t *testing.T, events int) (objects, size int) {
	t.Helper()
	ctx := t.Context()
	keys, err := s.store.List(ctx, outbox.DefaultPrefix, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]string, events)
	for _, k := range keys {
		obj, err := s.store.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		size += len(obj)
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
	rows, err := s.db.Admin.Query(ctx, "SELECT id::text FROM fence.outbox_event")
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != events {
		t.Fatalf("%d events in the outbox, want %d", len(ids), events)
	}
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			t.Fatalf("event %s is not in any object", id)
		}
	}
	if len(seen) != events {
		t.Fatalf("%d events in objects, want %d", len(seen), events)
	}
	return len(keys), size
}

// TestFR09_ExportedOnce kills exporter processes with SIGKILL at random
// moments, one or two replicas at a time, until the outbox is empty. Every
// event must end up in exactly one object.
func TestFR09_ExportedOnce(t *testing.T) {
	const events = 10000
	s := newStand(t, events)
	// The rate limit stretches the export over several seconds so that the
	// kills land in the middle of batches.
	extra := []string{"RUBICON_BATCH_SIZE=50", "RUBICON_MAX_EVENTS_PER_SECOND=2500"}

	var kills, recovered int
	deadline := time.Now().Add(3 * time.Minute)
	for round := 0; ; round++ {
		if pending, _ := s.pending(t); pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("outbox not drained in time")
		}
		replicas := 1 + round%2
		children := make([]*child, replicas)
		for i := range children {
			children[i] = s.start(t, extra...)
		}
		time.Sleep(time.Duration(150+rand.IntN(500)) * time.Millisecond) //nolint:gosec // test timing
		for _, c := range children {
			_ = c.cmd.Process.Kill()
			_ = c.cmd.Wait()
			kills++
			recovered += strings.Count(c.out.String(), "finished abandoned batch")
		}
	}
	pending, claimed := s.pending(t)
	t.Logf("kills: %d, abandoned batches finished by recover: %d, pending %d, claimed %d", kills, recovered, pending, claimed)
	if recovered == 0 {
		t.Log("no kill landed between claim and commit in this run")
	}
	objects, size := s.verify(t, events)
	t.Logf("%d events in %d objects, %d bytes compressed (%.1f bytes per event)", events, objects, size, float64(size)/events)
}

// TestFR09_GracefulShutdown sends SIGTERM in the middle of the export: the
// process exits 0 and leaves no batch claimed but not exported.
func TestFR09_GracefulShutdown(t *testing.T) {
	s := newStand(t, 3000)
	c := s.start(t, "RUBICON_BATCH_SIZE=100", "RUBICON_MAX_EVENTS_PER_SECOND=2000")
	time.Sleep(700 * time.Millisecond)
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Wait(); err != nil {
		t.Fatalf("exit: %v\n%s", err, c.out.String())
	}
	pending, claimed := s.pending(t)
	if claimed != 0 {
		t.Fatalf("%d events left claimed after SIGTERM\n%s", claimed, c.out.String())
	}
	if pending == 0 || pending == 3000 {
		t.Fatalf("pending = %d, the shutdown must come in the middle of the export", pending)
	}
}

// TestExportThroughput measures one exporter without faults; the numbers
// go to internal/outbox/README.md.
func TestExportThroughput(t *testing.T) {
	const events = 10000
	for _, batch := range []int{100, 500} {
		t.Run(fmt.Sprintf("batch=%d", batch), func(t *testing.T) {
			s := newStand(t, events)
			start := time.Now()
			c := s.start(t, fmt.Sprintf("RUBICON_BATCH_SIZE=%d", batch))
			for {
				if pending, _ := s.pending(t); pending == 0 {
					break
				}
				if time.Since(start) > time.Minute {
					t.Fatal("export too slow")
				}
				time.Sleep(10 * time.Millisecond)
			}
			elapsed := time.Since(start)
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
			_ = c.cmd.Wait()
			var maxLag float64
			if err := s.db.Admin.QueryRow(t.Context(),
				"SELECT extract(epoch FROM max(exported_at - ts))::float8 FROM fence.outbox_event").Scan(&maxLag); err != nil {
				t.Fatal(err)
			}
			objects, size := s.verify(t, events)
			t.Logf("batch %d: %d events in %s including start (%.0f events/s), %d objects, %.1f bytes per event, max delay %.2f s",
				batch, events, elapsed.Round(time.Millisecond), events/elapsed.Seconds(), objects, float64(size)/events, maxLag)
		})
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestExportDelay measures the delay from insert to export under a steady
// trickle of events with the default poll interval of the stand (1 s) and
// a short one.
func TestExportDelay(t *testing.T) {
	for _, poll := range []string{"1s", "100ms"} {
		t.Run("poll="+poll, func(t *testing.T) {
			s := newStand(t, 0)
			c := s.start(t, "RUBICON_POLL_INTERVAL="+poll)
			defer func() {
				_ = c.cmd.Process.Signal(syscall.SIGTERM)
				_ = c.cmd.Wait()
			}()
			const rounds, perRound = 40, 25
			for range rounds {
				if _, err := s.db.Admin.Exec(t.Context(), `
					INSERT INTO fence.outbox_event (type, gateway_id, lock_key, epoch)
					SELECT 'lock_acquired', 'gw', 'lock:k:' || i, '1:' || i FROM generate_series(1, $1) i`, perRound); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
			}
			deadline := time.Now().Add(30 * time.Second)
			for {
				if pending, _ := s.pending(t); pending == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("not exported in time")
				}
				time.Sleep(20 * time.Millisecond)
			}
			var p50, p99, mx float64
			if err := s.db.Admin.QueryRow(t.Context(), `
				SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY d), percentile_cont(0.99) WITHIN GROUP (ORDER BY d), max(d)
				  FROM (SELECT extract(epoch FROM exported_at - ts)::float8 AS d FROM fence.outbox_event) x`).Scan(&p50, &p99, &mx); err != nil {
				t.Fatal(err)
			}
			s.verify(t, rounds*perRound)
			t.Logf("poll %s: %d events at %d/s, delay p50 %.3f s, p99 %.3f s, max %.3f s", poll, rounds*perRound, perRound*20, p50, p99, mx)
		})
	}
}
