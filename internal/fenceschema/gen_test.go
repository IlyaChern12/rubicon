package fenceschema

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

var update = flag.Bool("update", false, "rewrite golden files")

func demoMappings() []contracts.Mapping {
	return []contracts.Mapping{
		{
			Name:           "account-balance",
			LockKeyPattern: "lock:account:{id}",
			Tables: []contracts.TableMapping{
				{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"},
				{Table: "billing.orders", KeyExpr: "'lock:account:' || {row}.account_id"},
			},
			Mode:         contracts.ModeProtect,
			LockStrategy: contracts.LockStrategyRow,
		},
		{
			Name:           "inventory",
			LockKeyPattern: "lock:sku:{sku}",
			Tables:         []contracts.TableMapping{{Table: "inventory", KeyExpr: "'lock:sku:' || upper({row}.sku)"}},
			Mode:           contracts.ModeObserve,
			LockStrategy:   contracts.LockStrategyAdvisory,
		},
	}
}

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs from golden file (run go test -update):\n%s", name, got)
	}
}

func TestProtectSQLGolden(t *testing.T) {
	got, err := ProtectSQL(demoMappings())
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "protect_demo.sql", got)

	again, err := ProtectSQL(demoMappings())
	if err != nil {
		t.Fatal(err)
	}
	if again != got {
		t.Fatal("generation is not deterministic")
	}
}

func TestDropSQLGolden(t *testing.T) {
	got, err := DropSQL([]string{"public.accounts", "inventory", "billing.orders", "accounts"})
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "drop_demo.sql", got)
}

func TestPlanRejects(t *testing.T) {
	valid := func() contracts.Mapping { return demoMappings()[0] }
	tests := []struct {
		name   string
		mutate func(*contracts.Mapping) []contracts.Mapping
	}{
		{"incomplete", func(m *contracts.Mapping) []contracts.Mapping { m.Mode = "strict"; return nil }},
		{"bad name", func(m *contracts.Mapping) []contracts.Mapping { m.Name = "a\nDROP TABLE x"; return nil }},
		{"quoted table", func(m *contracts.Mapping) []contracts.Mapping { m.Tables[0].Table = `public."Accounts"`; return nil }},
		{"three-part table", func(m *contracts.Mapping) []contracts.Mapping { m.Tables[0].Table = "db.public.accounts"; return nil }},
		{"bad key", func(m *contracts.Mapping) []contracts.Mapping {
			m.Tables[0].KeyExpr = "{row}.id || (SELECT 1)"
			return nil
		}},
		{"duplicate table", func(*contracts.Mapping) []contracts.Mapping {
			other := valid()
			other.Name = "other"
			other.Tables = other.Tables[:1]
			return []contracts.Mapping{other}
		}},
		{"same table spelled differently", func(m *contracts.Mapping) []contracts.Mapping {
			m.Tables[1].Table = "accounts"
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := valid()
			m.Tables = append([]contracts.TableMapping(nil), m.Tables...)
			extra := tt.mutate(&m)
			_, err := ProtectSQL(append([]contracts.Mapping{m}, extra...))
			if !errors.Is(err, ErrMapping) && !errors.Is(err, ErrKeyExpr) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestDropSQLRejectsBadTable(t *testing.T) {
	if _, err := DropSQL([]string{"x; DROP TABLE y"}); !errors.Is(err, ErrMapping) {
		t.Fatalf("got %v", err)
	}
	if s, err := DropSQL(nil); err != nil || s != "" {
		t.Fatalf("DropSQL(nil) = %q, %v", s, err)
	}
}

func TestFuncName(t *testing.T) {
	a := TableName{Schema: "a_b", Name: "c"}.FuncName()
	b := TableName{Schema: "a", Name: "b_c"}.FuncName()
	if a == b {
		t.Fatalf("collision: %s", a)
	}
	long := TableName{Schema: "public", Name: strings.Repeat("x", 63)}.FuncName()
	if len(long) > 63 {
		t.Fatalf("%s is longer than an identifier", long)
	}
	if !identRe.MatchString(long) {
		t.Fatalf("%s is not a plain identifier", long)
	}
}

func TestParseTableName(t *testing.T) {
	tn, err := ParseTableName("orders")
	if err != nil || tn.String() != "public.orders" || tn.Quoted() != `"public"."orders"` {
		t.Fatalf("ParseTableName = %+v, %v", tn, err)
	}
}
