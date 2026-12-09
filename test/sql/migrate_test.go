//go:build integration

package sqltest

import (
	"sync"
	"testing"

	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

func TestMigrateFromScratchAndAgain(t *testing.T) {
	db := srv.NewEmptyDatabase(t)
	ctx := t.Context()

	for range 2 {
		if err := fenceschema.Migrate(ctx, db.Admin); err != nil {
			t.Fatal(err)
		}
	}
	v, err := fenceschema.DBVersion(ctx, db.Admin)
	if err != nil {
		t.Fatal(err)
	}
	if v != fenceschema.Version() {
		t.Fatalf("db version %d, embedded %d", v, fenceschema.Version())
	}

	if err := fenceschema.MigrateDown(ctx, db.Admin, 0); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, db.Admin, "SELECT count(*) FROM pg_namespace WHERE nspname IN ('fence', 'fence_protect')"); n != 0 {
		t.Fatalf("%d fence schemas left after migrating down", n)
	}
	if err := fenceschema.Migrate(ctx, db.Admin); err != nil {
		t.Fatalf("migrate after down: %v", err)
	}
}

func TestMigrateConcurrently(t *testing.T) {
	db := srv.NewEmptyDatabase(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() { errs <- fenceschema.Migrate(t.Context(), db.Admin) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := queryInt(t, db.Admin, "SELECT count(*) FROM fence.meta"); n != 1 {
		t.Fatalf("meta has %d rows", n)
	}
}

func TestMigrationObjectsOwnedByOwner(t *testing.T) {
	db := srv.NewDatabase(t)
	n := queryInt(t, db.Admin, `
		SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'fence' AND pg_get_userbyid(c.relowner) <> 'rubicon_owner'`)
	if n != 0 {
		t.Fatalf("%d relations in fence are not owned by rubicon_owner", n)
	}
	n = queryInt(t, db.Admin, `
		SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		 WHERE n.nspname = 'fence' AND has_function_privilege('public', p.oid, 'EXECUTE')`)
	if n != 0 {
		t.Fatalf("%d fence functions are executable by PUBLIC", n)
	}
}
