package fenceschema

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/IlyaChern12/rubicon/sql/migrations"
)

// VersionTable is the goose bookkeeping table. It lives in public under its
// own name so that it cannot collide with goose migrations of the
// application itself.
const VersionTable = "rubicon_schema_version"

// Migrate applies all pending migrations of the fence schema. It must run as
// a superuser or as a role that is a member of every role the migrations
// create. Concurrent calls against one database are serialized by a session
// advisory lock, so every gateway or control plane replica may call it at
// start.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return withProvider(pool, func(p *goose.Provider) error {
		if _, err := p.Up(ctx); err != nil {
			return fmt.Errorf("fenceschema: migrate up: %w", err)
		}
		return nil
	})
}

// MigrateDown rolls the fence schema back to the given version; 0 removes it
// completely. Roles are cluster-wide and are kept.
func MigrateDown(ctx context.Context, pool *pgxpool.Pool, version int64) error {
	return withProvider(pool, func(p *goose.Provider) error {
		if _, err := p.DownTo(ctx, version); err != nil {
			return fmt.Errorf("fenceschema: migrate down to %d: %w", version, err)
		}
		return nil
	})
}

// DBVersion reports the migration version applied to the database.
func DBVersion(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var v int64
	err := withProvider(pool, func(p *goose.Provider) error {
		var err error
		v, err = p.GetDBVersion(ctx)
		if err != nil {
			return fmt.Errorf("fenceschema: read schema version: %w", err)
		}
		return nil
	})
	return v, err
}

func withProvider(pool *pgxpool.Pool, fn func(*goose.Provider) error) (err error) {
	db := stdlib.OpenDBFromPool(pool)
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("fenceschema: close migration connection: %w", cerr)
		}
	}()

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("fenceschema: migration lock: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS,
		goose.WithTableName(VersionTable),
		goose.WithSessionLocker(locker),
		goose.WithDisableGlobalRegistry(true),
	)
	if err != nil {
		return fmt.Errorf("fenceschema: migration provider: %w", err)
	}
	return fn(p)
}

// Version is the latest migration version embedded in the binary.
func Version() int64 {
	v, err := latestVersion(migrations.FS)
	if err != nil {
		// The embedded files are checked by tests; a bad name cannot ship.
		panic(err)
	}
	return v
}

func latestVersion(fsys fs.FS) (int64, error) {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return 0, fmt.Errorf("fenceschema: list migrations: %w", err)
	}
	var latest int64
	for _, name := range names {
		prefix, _, ok := strings.Cut(path.Base(name), "_")
		if !ok {
			return 0, fmt.Errorf("fenceschema: migration %s has no version prefix", name)
		}
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("fenceschema: migration %s has an invalid version", name)
		}
		latest = max(latest, v)
	}
	if latest == 0 {
		return 0, fmt.Errorf("fenceschema: no migrations embedded")
	}
	return latest, nil
}
