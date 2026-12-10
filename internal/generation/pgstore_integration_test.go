//go:build integration

package generation

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestFR11_PGStoreIdempotent runs the store against PostgreSQL with a
// stand-in for fence.next_generation (testdata/next_generation.sql).
func TestFR11_PGStoreIdempotent(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:17-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_PASSWORD": "test", "POSTGRES_DB": "rubicon"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, "postgres://postgres:test@"+host+":"+port.Port()+"/rubicon?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ddl, err := os.ReadFile("testdata/next_generation.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}

	store := NewPGStore(pool)
	// Gateway replicas detect the same failover at the same time.
	var wg sync.WaitGroup
	got := make([]int64, 16)
	for i := range got {
		wg.Go(func() {
			g, err := store.NextGeneration(ctx, "replid-a")
			if err != nil {
				t.Error(err)
			}
			got[i] = g
		})
	}
	wg.Wait()
	for _, g := range got {
		if g != got[0] {
			t.Fatalf("different generations for one replid: %v", got)
		}
	}
	b, err := store.NextGeneration(ctx, "replid-b")
	if err != nil || b <= got[0] {
		t.Fatalf("next replid = %d, %v (first %d)", b, err, got[0])
	}

	tr := NewTracker(store, TrackerOptions{})
	if g, err := tr.Generation(ctx, "replid-b"); err != nil || g != b {
		t.Fatalf("tracker = %d, %v", g, err)
	}
}
