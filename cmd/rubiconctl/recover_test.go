package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

func TestRecoverAndAuditFlags(t *testing.T) {
	t.Setenv(envAuditDSN, "")
	unreachable := "postgres://auditor:x@127.0.0.1:1/db?connect_timeout=1"
	out := filepath.Join(t.TempDir(), "fix.sql")
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"recover without key", []string{"recover", "--out", out, "--dsn", unreachable}, "--lock-key, --out and --dsn are required"},
		{"recover bad from", []string{"recover", "--lock-key", "k", "--out", out, "--dsn", unreachable, "--from", "monday"}, "--from"},
		{"recover bad to", []string{"recover", "--lock-key", "k", "--out", out, "--dsn", unreachable, "--to", "later"}, "--to"},
		{"recover empty range", []string{"recover", "--lock-key", "k", "--out", out, "--dsn", unreachable, "--since", "0s"}, "--from must be before --to"},
		{"recover unreachable", []string{"recover", "--lock-key", "k", "--out", out, "--dsn", unreachable}, "connect"},
		{"tail without dsn", []string{"audit", "tail"}, "--dsn is required"},
		{"tail unreachable", []string{"audit", "tail", "--dsn", unreachable}, "connect"},
		{"export without endpoint", []string{"audit", "export"}, "endpoint and bucket are required"},
		{"export bad range", []string{"audit", "export", "--s3-endpoint", "127.0.0.1:1", "--from", "x"}, "--from"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := execute(context.Background(), tt.args, &stdout, &stderr, lookupMap(nil))
			if code != 1 || !strings.Contains(stderr.String(), tt.wantErr) {
				t.Fatalf("code %d, stderr %q, want %q", code, stderr.String(), tt.wantErr)
			}
		})
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("no script may be written when recover fails")
	}
}

func TestTimeRange(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tr := timeRange{since: time.Hour}
	from, to, err := tr.resolve(now)
	if err != nil || !to.Equal(now) || !from.Equal(now.Add(-time.Hour)) {
		t.Fatalf("default range %s..%s, %v", from, to, err)
	}
	tr = timeRange{from: "2026-12-09T08:00:00Z", to: "2026-12-09T09:00:00Z", since: time.Minute}
	from, to, err = tr.resolve(now)
	if err != nil || from.Hour() != 8 || to.Hour() != 9 {
		t.Fatalf("explicit range %s..%s, %v", from, to, err)
	}
}

func TestRecoverResultTable(t *testing.T) {
	ts := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	r := recoverResult{Windows: []snapshot.Window{
		{Epoch: "1:1", ClientID: "pod-a", Start: ts, End: ts, Released: true, Accepted: []snapshot.Write{{}}},
		{
			Epoch: "1:2", Start: ts, End: ts, Partial: []string{snapshot.PartialNotReleased}, SupersededBy: "1:3",
			Tables: []snapshot.TableState{{
				Table: "public.accounts", Before: json.RawMessage(`{"id":1}`),
				Current: []json.RawMessage{json.RawMessage(`{"id":1,"b":2}`)},
			}},
		},
	}}
	rows := r.rows()
	if len(rows) != 2 || len(rows[0]) != len(r.header()) {
		t.Fatalf("rows %v", rows)
	}
	if rows[0][4] != "complete" || rows[0][8] != "1 accepted" || rows[1][1] != "-" || rows[1][5] != "1:3" || rows[1][7] != `{"id":1}` {
		t.Fatalf("rows %v", rows)
	}
	ev := auditEvents{{TS: "t", Type: "lock_acquired", GatewayID: "gw"}}
	if got := ev.rows(); len(got) != 1 || got[0][3] != "-" || len(got[0]) != len(ev.header()) {
		t.Fatalf("audit rows %v", got)
	}
}

func TestCreateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.sql")
	write := func(s string) func(io.Writer) error {
		return func(w io.Writer) error {
			_, err := io.WriteString(w, s)
			return err
		}
	}
	if err := createFile(path, false, write("one")); err != nil {
		t.Fatal(err)
	}
	if err := createFile(path, false, write("two")); err == nil {
		t.Fatal("existing file overwritten without --force")
	}
	if err := createFile(path, true, write("three")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "three" {
		t.Fatalf("file = %q", b)
	}
}

type syncWriter struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
