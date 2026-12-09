//go:build integration

package sqltest

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

func nextGeneration(t *testing.T, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, replid string,
) int64 {
	t.Helper()
	var g int64
	if err := q.QueryRow(t.Context(), contracts.NextGenerationQuery, replid).Scan(&g); err != nil {
		t.Fatalf("next_generation(%s): %v", replid, err)
	}
	return g
}

func TestFR11_NextGeneration(t *testing.T) {
	db := srv.NewDatabase(t)
	gw := db.Connect(t, contracts.RoleGateway, rolePassword)

	g1 := nextGeneration(t, gw, "replid-a")
	if again := nextGeneration(t, gw, "replid-a"); again != g1 {
		t.Fatalf("same replid gave %d then %d", g1, again)
	}
	g2 := nextGeneration(t, gw, "replid-b")
	if g2 <= g1 {
		t.Fatalf("new replid gave %d after %d", g2, g1)
	}
	// Flapping back to an old replid never reuses its generation.
	if g3 := nextGeneration(t, gw, "replid-a"); g3 <= g2 {
		t.Fatalf("old replid gave %d after %d", g3, g2)
	}

	var cur int64
	var replid string
	if err := db.Admin.QueryRow(t.Context(), "SELECT current_generation, last_master_replid FROM fence.meta").Scan(&cur, &replid); err != nil {
		t.Fatal(err)
	}
	if cur != g2+1 || replid != "replid-a" {
		t.Fatalf("meta = %d %s", cur, replid)
	}
	if n := queryInt(t, db.Admin, "SELECT count(*) FROM fence.generation_history"); n != 3 {
		t.Fatalf("%d history rows", n)
	}
	if n := queryInt(t, db.Admin, "SELECT count(*) FROM fence.outbox_event WHERE type = 'generation_changed'"); n != 3 {
		t.Fatalf("%d generation_changed events", n)
	}

	_, err := gw.Exec(t.Context(), contracts.NextGenerationQuery, "")
	if pgError(t, err).Code != "22023" {
		t.Fatalf("empty replid: %v", err)
	}
}

func TestFR11_NextGenerationConcurrentSameReplid(t *testing.T) {
	db := srv.NewDatabase(t)
	gw := db.Connect(t, contracts.RoleGateway, rolePassword)
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		got = map[int64]int{}
	)
	for range 16 {
		wg.Go(func() {
			g := nextGeneration(t, gw, "replid-x")
			mu.Lock()
			got[g]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(got) != 1 {
		t.Fatalf("gateways got different generations for one replid: %v", got)
	}
}

func TestCompactionRaisesMinGeneration(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	ctl := d.db.Connect(t, contracts.RoleControl, rolePassword)

	// Generation 1 started two days ago, 2 a day ago, 3 just now.
	mustExec(t, d.db.Admin, `
		INSERT INTO fence.generation_history (generation, master_replid, started_at) VALUES
			(1, 'a', now() - interval '2 days'), (2, 'b', now() - interval '1 day'), (3, 'c', now());
		UPDATE fence.meta SET current_generation = 3;
		INSERT INTO fence.fence_state (lock_key, generation, counter, owner_client, updated_at) VALUES
			('old-1', 1, 5, 'pod-a', now() - interval '2 days'),
			('old-2', 1, 9, 'pod-a', now() - interval '20 hours'),
			('gen-2', 2, 1, 'pod-b', now() - interval '20 hours'),
			('fresh', 3, 1, 'pod-c', now());`)

	var deleted int64
	if err := ctl.QueryRow(t.Context(), "SELECT fence.compact('12 hours')").Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	if deleted != 2 {
		t.Fatalf("deleted %d rows, want the two of generation 1", deleted)
	}
	if m := queryInt(t, d.db.Admin, "SELECT min_generation FROM fence.meta"); m != 2 {
		t.Fatalf("min_generation %d, want 2", m)
	}
	// The deleted key cannot be taken back by a holder of generation 1.
	checkRejected(t, d.enterAs(t, "pod-z", "old-1", "1:6"), contracts.ReasonStaleGeneration, fenceschema.StageEnter)
	if err := d.enterAs(t, "pod-z", "old-1", "2:1"); err != nil {
		t.Fatal(err)
	}

	// The floor never goes down.
	if err := ctl.QueryRow(t.Context(), "SELECT fence.compact('3 days')").Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	if m := queryInt(t, d.db.Admin, "SELECT min_generation FROM fence.meta"); m != 2 {
		t.Fatalf("min_generation went to %d", m)
	}
	_, err := ctl.Exec(t.Context(), "SELECT fence.compact('0')")
	if pgError(t, err).Code != "22023" {
		t.Fatalf("zero horizon: %v", err)
	}
}

func TestCompactionSkipsLockedRows(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, `
		INSERT INTO fence.generation_history (generation, master_replid, started_at) VALUES
			(1, 'a', now() - interval '2 days'), (2, 'b', now() - interval '1 day');
		INSERT INTO fence.fence_state (lock_key, generation, counter, owner_client, updated_at) VALUES
			('busy', 1, 1, 'pod-a', now() - interval '2 days'), ('idle', 1, 1, 'pod-a', now() - interval '2 days');`)

	tx, err := d.db.Admin.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	mustExec(t, tx, "SELECT 1 FROM fence.fence_state WHERE lock_key = 'busy' FOR SHARE")

	if n := queryInt(t, d.db.Admin, "SELECT fence.compact('12 hours')"); n != 1 {
		t.Fatalf("deleted %d rows", n)
	}
	if n := queryInt(t, d.db.Admin, "SELECT count(*) FROM fence.fence_state WHERE lock_key = 'busy'"); n != 1 {
		t.Fatal("locked row deleted")
	}
}

func TestHoldHistogramPartitions(t *testing.T) {
	db := srv.NewDatabase(t)
	ctl := db.Connect(t, contracts.RoleControl, rolePassword)
	gw := db.Connect(t, contracts.RoleGateway, rolePassword)

	mustExec(t, gw, `INSERT INTO fence.hold_histogram (pattern, gateway_id, bucket_start, window_ms, sample_count, histogram)
		VALUES ('lock:account:{id}', 'gw-1', now(), 10000, 3, '\x00')`)

	// Forty days later: the first partitions leave the retention window.
	var dropped int64
	if err := ctl.QueryRow(t.Context(), "SELECT fence.maintain_hold_histogram(now() + interval '40 days')").Scan(&dropped); err != nil {
		t.Fatal(err)
	}
	if dropped == 0 {
		t.Fatal("no partitions dropped")
	}
	if n := queryInt(t, db.Admin, "SELECT count(*) FROM fence.hold_histogram"); n != 0 {
		t.Fatalf("%d rows survived retention", n)
	}
	mustExec(t, gw, `INSERT INTO fence.hold_histogram (pattern, gateway_id, bucket_start, window_ms, sample_count, histogram)
		VALUES ('lock:account:{id}', 'gw-1', now() + interval '40 days', 10000, 3, '\x00')`)
	if n := queryInt(t, ctl, "SELECT fence.maintain_hold_histogram(now() + interval '40 days')"); n != 0 {
		t.Fatalf("second call dropped %d partitions", n)
	}
}
