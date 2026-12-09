package fenceschema

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type fakeExec struct {
	sql []string
	err error
}

func (f *fakeExec) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.sql = append(f.sql, sql)
	return pgconn.CommandTag{}, f.err
}

func TestApplyProtection(t *testing.T) {
	ex := &fakeExec{}
	if err := ApplyProtection(t.Context(), ex, demoMappings()); err != nil {
		t.Fatal(err)
	}
	if len(ex.sql) != 1 || !strings.Contains(ex.sql[0], "CREATE TRIGGER rubicon_protect") {
		t.Fatalf("sent %q", ex.sql)
	}

	bad := demoMappings()
	bad[0].Tables[0].KeyExpr = "{row}.id; DROP TABLE x"
	ex = &fakeExec{}
	if err := ApplyProtection(t.Context(), ex, bad); !errors.Is(err, ErrKeyExpr) || len(ex.sql) != 0 {
		t.Fatalf("err %v, sent %q", err, ex.sql)
	}

	boom := errors.New("boom")
	if err := ApplyProtection(t.Context(), &fakeExec{err: boom}, demoMappings()); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestDropProtection(t *testing.T) {
	ex := &fakeExec{}
	if err := DropProtection(t.Context(), ex, nil); err != nil || len(ex.sql) != 0 {
		t.Fatalf("empty drop: %v, sent %q", err, ex.sql)
	}
	if err := DropProtection(t.Context(), ex, []string{"accounts"}); err != nil || len(ex.sql) != 1 {
		t.Fatalf("drop: %v, sent %q", err, ex.sql)
	}
	if err := DropProtection(t.Context(), ex, []string{"a b"}); !errors.Is(err, ErrMapping) {
		t.Fatalf("got %v", err)
	}
	boom := errors.New("boom")
	if err := DropProtection(t.Context(), &fakeExec{err: boom}, []string{"accounts"}); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestGrantApplicationRole(t *testing.T) {
	ex := &fakeExec{}
	if err := GrantApplicationRole(t.Context(), ex, `app"x`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ex.sql[0], `TO "app""x"`) {
		t.Fatalf("role not quoted: %s", ex.sql[0])
	}
	boom := errors.New("boom")
	if err := GrantApplicationRole(t.Context(), &fakeExec{err: boom}, "app"); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

type failingBeginner struct{ err error }

func (f failingBeginner) Begin(context.Context) (pgx.Tx, error) { return nil, f.err }

func TestPublishMappingsErrors(t *testing.T) {
	bad := demoMappings()
	bad[1].Mode = ""
	if _, err := PublishMappings(t.Context(), failingBeginner{}, "test", "", bad); !errors.Is(err, ErrMapping) {
		t.Fatalf("got %v", err)
	}
	boom := errors.New("boom")
	if _, err := PublishMappings(t.Context(), failingBeginner{err: boom}, "test", "", demoMappings()); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}
