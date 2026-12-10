//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	for _, r := range []string{contracts.RoleAuditor, contracts.RoleExporter} {
		if err := pg.SetLogin(ctx, r, rolePassword); err != nil {
			log.Fatal(err)
		}
	}
	code := m.Run()
	_ = minio.Terminate(ctx)
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

// journalDB holds the journal of an owner whose second write was rejected
// after the first one went through.
func journalDB(t *testing.T) *fencetest.Database {
	t.Helper()
	ctx := t.Context()
	db := pg.NewDatabase(t)
	if _, err := db.Admin.Exec(ctx, `
		CREATE TABLE accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
		INSERT INTO accounts VALUES (1, 70);
		GRANT SELECT ON accounts TO rubicon_auditor;`); err != nil {
		t.Fatal(err)
	}
	mappings := []contracts.Mapping{{
		Name: "account", LockKeyPattern: "lock:account:{id}", Mode: contracts.ModeProtect, LockStrategy: contracts.LockStrategyRow,
		Tables: []contracts.TableMapping{{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"}},
	}}
	if _, err := fenceschema.PublishMappings(ctx, db.Admin, "test", "", mappings); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Admin.Exec(ctx, `
		INSERT INTO fence.outbox_event (type, gateway_id, client_id, lock_key, epoch, table_name, mode, details) VALUES
		  ('txn_entered', 'gw-1', 'pod-a', 'lock:account:1', '2:4', NULL, 'protect', '{}'),
		  ('write_accepted', 'gw-1', 'pod-a', 'lock:account:1', '2:4', 'public.accounts', 'protect', '{"operation":"UPDATE"}'),
		  ('write_rejected', 'gw-1', 'pod-a', 'lock:account:1', '2:4', 'public.accounts', 'protect', '{"reason":"foreign_owner"}'),
		  ('lock_acquired', 'gw-1', 'pod-b', 'lock:account:2', '2:5', NULL, NULL, '{}');
		INSERT INTO fence.before_image (table_name, lock_key, epoch, client_id, operation, row_data)
		VALUES ('public.accounts', 'lock:account:1', '2:4', 'pod-a', 'UPDATE', '{"id": 1, "balance": 100}');`); err != nil {
		t.Fatal(err)
	}
	return db
}

func run(t *testing.T, args ...string) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := execute(t.Context(), args, &stdout, &stderr, lookupMap(nil)); code != 0 {
		t.Fatalf("rubiconctl %s: code %d: %s", strings.Join(args, " "), code, stderr.String())
	}
	return stdout.String(), stderr.String()
}

func TestFR09_RecoverCommand(t *testing.T) {
	db := journalDB(t)
	dsn := db.DSN(contracts.RoleAuditor, rolePassword)
	out := filepath.Join(t.TempDir(), "fix.sql")
	stdout, stderr := run(t, "recover", "--dsn", dsn, "--lock-key", "lock:account:1", "--out", out, "-o", "json")
	var res recoverResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout)
	}
	if len(res.Windows) != 1 || res.Windows[0].Epoch != "2:4" || len(res.Windows[0].Tables) != 1 ||
		compactJSON(t, res.Windows[0].Tables[0].Current[0]) != `{"id":1,"balance":70}` {
		t.Fatalf("windows %+v", res.Windows)
	}
	if !strings.Contains(stderr, "nothing was applied") {
		t.Fatalf("stderr %q", stderr)
	}
	script, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `'{"id":1,"balance":100}'::jsonb`) || !strings.HasSuffix(string(script), "ROLLBACK;\n") {
		t.Fatalf("script:\n%s", script)
	}

	table, _ := run(t, "recover", "--dsn", dsn, "--lock-key", "lock:account:1", "--out", out, "--force")
	if !strings.Contains(table, "write_rejected,not_released") {
		t.Fatalf("table:\n%s", table)
	}
}

func TestAuditTailCommand(t *testing.T) {
	db := journalDB(t)
	dsn := db.DSN(contracts.RoleAuditor, rolePassword)
	stdout, _ := run(t, "audit", "tail", "--dsn", dsn, "-o", "json")
	var recs []outbox.Record
	if err := json.Unmarshal([]byte(stdout), &recs); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout)
	}
	if len(recs) != 4 {
		t.Fatalf("%d events", len(recs))
	}
	stdout, _ = run(t, "audit", "tail", "--dsn", dsn, "--lock-key", "lock:account:2")
	if !strings.Contains(stdout, "lock_acquired") || strings.Contains(stdout, "write_accepted") {
		t.Fatalf("filtered tail:\n%s", stdout)
	}

	ctx, cancel := context.WithCancel(t.Context())
	var buf syncWriter
	done := make(chan int, 1)
	go func() {
		done <- execute(ctx, []string{"audit", "tail", "--dsn", dsn, "--follow", "--interval", "50ms"}, &buf, &bytes.Buffer{}, lookupMap(nil))
	}()
	waitFor(t, func() bool { return strings.Count(buf.String(), "\n") == 4 })
	if _, err := db.Admin.Exec(t.Context(), `INSERT INTO fence.outbox_event (type, gateway_id) VALUES ('fail_closed', 'gw-2')`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(buf.String(), `"gateway_id":"gw-2"`) })
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("follow exited with %d", code)
	}
}

func TestAuditExportCommand(t *testing.T) {
	db := journalDB(t)
	bucket := minio.NewBucket(t, true)
	store := minio.Store(t, bucket, s3store.ConditionalAuto)
	exp, err := outbox.NewExporter(outbox.NewPGQueue(db.Connect(t, contracts.RoleExporter, rolePassword)), store, outbox.Config{BatchSize: 2}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for {
		n, err := exp.ExportOnce(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	t.Setenv(envS3AccessKey, s3test.AccessKey)
	t.Setenv(envS3SecretKey, s3test.SecretKey)
	stdout, stderr := run(t, "audit", "export", "--s3-endpoint", minio.Endpoint, "--s3-bucket", bucket, "--since", "1h")
	if strings.Count(stdout, "\n") != 4 || !strings.Contains(stderr, "4 events") {
		t.Fatalf("export:\n%s\n%s", stdout, stderr)
	}
	if !strings.Contains(stdout, `"before_image":"`+snapshot.ObjectKey(snapshot.DefaultPrefix, "public.accounts", "lock:account:1", "2:4")+`"`) {
		t.Fatalf("write_accepted lacks the before-image link:\n%s", stdout)
	}
	out := filepath.Join(t.TempDir(), "journal.jsonl")
	run(t, "audit", "export", "--s3-endpoint", minio.Endpoint, "--s3-bucket", bucket, "--since", "1h", "--type", "write_rejected", "--out", out)
	b, err := os.ReadFile(out)
	if err != nil || strings.Count(string(b), "\n") != 1 {
		t.Fatalf("file %q, %v", b, err)
	}
}

func compactJSON(t *testing.T, b []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}
