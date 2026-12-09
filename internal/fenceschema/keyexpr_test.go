package fenceschema

import (
	"errors"
	"strings"
	"testing"
)

func TestParseKeyExpr(t *testing.T) {
	tests := []struct {
		src     string
		wantNew string
		wantCol []string
	}{
		{"'lock:account:' || {row}.id", `'lock:account:' || NEW."id"`, []string{"id"}},
		{"{row}.ID::text", `NEW."id"::text`, []string{"id"}},
		{`{row}."Sku"`, `NEW."Sku"`, []string{"Sku"}},
		{`{row}."a""b"`, `NEW."a""b"`, []string{`a"b`}},
		{"'it''s:' || lower({row}.code)", `'it''s:' || lower(NEW."code")`, []string{"code"}},
		{"concat_ws(':', 'lock', {row}.a, {row}.b)", `concat_ws(':', 'lock', NEW."a", NEW."b")`, []string{"a", "b"}},
		{"COALESCE({row}.x, 0)::TEXT", `coalesce(NEW."x", 0)::text`, []string{"x"}},
		{"('k:' || ({row}.id))", `('k:' || (NEW."id"))`, []string{"id"}},
		{"md5()|| {row}.id", `md5() || NEW."id"`, []string{"id"}},
		{"'a'\n||\t{row}.id :: bigint", `'a' || NEW."id"::bigint`, []string{"id"}},
	}
	for _, tt := range tests {
		t.Run(tt.src, func(t *testing.T) {
			k, err := ParseKeyExpr(tt.src)
			if err != nil {
				t.Fatal(err)
			}
			if got := k.Render("NEW"); got != tt.wantNew {
				t.Errorf("Render = %s, want %s", got, tt.wantNew)
			}
			if got := k.Render("OLD"); got != strings.ReplaceAll(tt.wantNew, "NEW.", "OLD.") {
				t.Errorf("Render(OLD) = %s", got)
			}
			if got := strings.Join(k.Columns(), ","); got != strings.Join(tt.wantCol, ",") {
				t.Errorf("Columns = %s", got)
			}
		})
	}
}

func TestParseKeyExprRejects(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{"empty", ""},
		{"blank", "  "},
		{"no column", "'lock:1'"},
		{"subquery", "(SELECT 1) || {row}.id"},
		{"select keyword", "select || {row}.id"},
		{"forbidden function", "pg_sleep(1) || {row}.id"},
		{"function without parens", "lower || {row}.id"},
		{"schema-qualified", "pg_catalog.lower({row}.id)"},
		{"other row", "NEW.id"},
		{"bare placeholder", "{row}"},
		{"placeholder without column", "{row}. || 'a'"},
		{"semicolon", "{row}.id; DROP TABLE x"},
		{"comment", "{row}.id -- x"},
		{"block comment", "{row}.id /* x */"},
		{"dollar in literal", "'$rubicon$' || {row}.id"},
		{"dollar quote", "$$x$$ || {row}.id"},
		{"backslash", `'a\' || {row}.id`},
		{"unterminated literal", "'abc || {row}.id"},
		{"unterminated quoted column", `{row}."id`},
		{"empty quoted column", `{row}."" || 'a'`},
		{"long column", "{row}." + strings.Repeat("a", 64)},
		{"long quoted column", `{row}."` + strings.Repeat("a", 64) + `"`},
		{"cast to regclass", "{row}.id::regclass"},
		{"cast without type", "{row}.id::"},
		{"other operator", "{row}.id + 1"},
		{"dangling concat", "{row}.id ||"},
		{"leading concat", "|| {row}.id"},
		{"unbalanced paren", "({row}.id"},
		{"extra paren", "{row}.id)"},
		{"comma outside call", "{row}.id, 1"},
		{"bad argument separator", "lower({row}.id 1)"},
		{"unterminated call", "lower({row}.id,"},
		{"unterminated call 2", "lower("},
		{"call missing paren", "lower"},
		{"too long", "{row}.id || '" + strings.Repeat("a", maxKeyExprLen) + "'"},
		{"too deep", strings.Repeat("(", maxKeyExprDepth+2) + "{row}.id" + strings.Repeat(")", maxKeyExprDepth+2)},
		{"nul byte", "'a\x00' || {row}.id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseKeyExpr(tt.src)
			if !errors.Is(err, ErrKeyExpr) {
				t.Fatalf("ParseKeyExpr(%q) = %v, want ErrKeyExpr", tt.src, err)
			}
		})
	}
}

// FuzzParseKeyExpr checks that the parser never panics and that whatever it
// accepts renders into an expression it accepts again (with {row} back in
// place of NEW), with the same columns. A rendered expression must never
// contain '$', which could end the dollar-quoted function body, or a
// backslash, whose meaning depends on standard_conforming_strings.
func FuzzParseKeyExpr(f *testing.F) {
	for _, s := range []string{
		"'lock:account:' || {row}.id",
		`concat_ws(':', 'a', {row}."B""c", lower({row}.d))::text`,
		"coalesce({row}.x, 0)::bigint",
		"((({row}.id)))",
		"'it''s' || {row}.id",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		k, err := ParseKeyExpr(src)
		if err != nil {
			return
		}
		out := k.Render("NEW")
		for _, bad := range []string{"$", "\\"} {
			if strings.Contains(out, bad) {
				t.Fatalf("rendered %q contains %q", out, bad)
			}
		}
		again, err := ParseKeyExpr(k.Render("{row}"))
		if err != nil {
			t.Fatalf("rendered %q does not parse: %v", out, err)
		}
		if strings.Join(again.Columns(), "\x00") != strings.Join(k.Columns(), "\x00") {
			t.Fatalf("columns changed: %q vs %q", again.Columns(), k.Columns())
		}
		if again.Render("NEW") != out {
			t.Fatalf("render not stable: %q vs %q", again.Render("NEW"), out)
		}
	})
}
