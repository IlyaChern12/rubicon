package fenceschema

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/sql/templates"
)

// Trigger names on a protected table.
const (
	ProtectTrigger   = "rubicon_protect"
	PrecommitTrigger = "rubicon_precommit"
)

// ProtectSchema holds the generated trigger functions.
const ProtectSchema = "fence_protect"

// ErrMapping is wrapped by mapping errors found while generating triggers.
var ErrMapping = errors.New("invalid mapping")

var (
	identRe       = regexp.MustCompile(`^[a-z_][a-z0-9_$]{0,62}$`)
	mappingNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	nonIdentRe    = regexp.MustCompile(`[^a-z0-9_]+`)
)

// TableName is a schema-qualified table of unquoted lower-case identifiers.
type TableName struct {
	Schema string
	Name   string
}

// ParseTableName accepts "schema.table" or "table", which means
// "public.table". Quoted identifiers are not supported: protected tables are
// expected to follow the usual lower-case naming.
func ParseTableName(s string) (TableName, error) {
	schema, name, ok := strings.Cut(s, ".")
	if !ok {
		schema, name = "public", s
	}
	if !identRe.MatchString(schema) || !identRe.MatchString(name) {
		return TableName{}, fmt.Errorf("%w: table %q must be [schema.]table of lower-case identifiers", ErrMapping, s)
	}
	return TableName{Schema: schema, Name: name}, nil
}

// String returns schema.table.
func (t TableName) String() string { return t.Schema + "." + t.Name }

// Quoted returns "schema"."table".
func (t TableName) Quoted() string { return quoteIdent(t.Schema) + "." + quoteIdent(t.Name) }

// FuncName is the name of the generated trigger function in ProtectSchema.
// The hash keeps names of tables like a_b.c and a.b_c apart after
// sanitizing and truncation.
func (t TableName) FuncName() string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(t.String()))
	base := nonIdentRe.ReplaceAllString(t.Schema+"_"+t.Name, "_")
	if len(base) > 40 {
		base = base[:40]
	}
	return fmt.Sprintf("protect_%s_%08x", base, h.Sum32())
}

// Protection is one protected table resolved from a mapping.
type Protection struct {
	Mapping  string
	Table    TableName
	Key      *KeyExpr
	Mode     contracts.Mode
	Strategy contracts.LockStrategy
}

// Plan validates mappings and resolves them into protections sorted by
// table. A table may belong to one mapping only.
func Plan(mappings []contracts.Mapping) ([]Protection, error) {
	var out []Protection
	seen := map[TableName]string{}
	for _, m := range mappings {
		if err := m.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrMapping, err)
		}
		if !mappingNameRe.MatchString(m.Name) {
			return nil, fmt.Errorf("%w: name %q must match %s", ErrMapping, m.Name, mappingNameRe)
		}
		for _, tm := range m.Tables {
			table, err := ParseTableName(tm.Table)
			if err != nil {
				return nil, fmt.Errorf("mapping %q: %w", m.Name, err)
			}
			if other, dup := seen[table]; dup {
				return nil, fmt.Errorf("%w: table %s is in mappings %q and %q", ErrMapping, table, other, m.Name)
			}
			seen[table] = m.Name
			key, err := ParseKeyExpr(tm.KeyExpr)
			if err != nil {
				return nil, fmt.Errorf("mapping %q, table %s: %w", m.Name, table, err)
			}
			out = append(out, Protection{Mapping: m.Name, Table: table, Key: key, Mode: m.Mode, Strategy: m.LockStrategy})
		}
	}
	slices.SortFunc(out, func(a, b Protection) int { return strings.Compare(a.Table.String(), b.Table.String()) })
	return out, nil
}

// ProtectSQL returns an idempotent script that creates or replaces the
// protection trigger and the deferred pre-commit trigger of every table of
// the mappings. The script must run as a superuser or as rubicon_control
// with the TRIGGER privilege on the tables.
func ProtectSQL(mappings []contracts.Mapping) (string, error) {
	plan, err := Plan(mappings)
	if err != nil {
		return "", err
	}
	return render("protect_trigger.sql.tmpl", plan, func(p Protection) templateData {
		return templateData{
			Mapping:  p.Mapping,
			Table:    p.Table.String(),
			QTable:   p.Table.Quoted(),
			Func:     p.Table.FuncName(),
			Mode:     string(p.Mode),
			Strategy: string(p.Strategy),
			NewKey:   p.Key.Render("NEW"),
			OldKey:   p.Key.Render("OLD"),
		}
	})
}

// DropSQL returns an idempotent script that removes the protection of the
// tables. The tables themselves must exist.
func DropSQL(tables []string) (string, error) {
	names := make([]TableName, 0, len(tables))
	for _, s := range tables {
		t, err := ParseTableName(s)
		if err != nil {
			return "", err
		}
		names = append(names, t)
	}
	slices.SortFunc(names, func(a, b TableName) int { return strings.Compare(a.String(), b.String()) })
	names = slices.Compact(names)
	return render("drop_trigger.sql.tmpl", names, func(t TableName) templateData {
		return templateData{Table: t.String(), QTable: t.Quoted(), Func: t.FuncName()}
	})
}

type templateData struct {
	Mapping, Table, QTable, Func, Mode, Strategy, NewKey, OldKey string
}

func render[T any](name string, items []T, data func(T) templateData) (string, error) {
	tmpl, err := template.New(name).Funcs(template.FuncMap{"lit": quoteLiteral}).ParseFS(templates.FS, name)
	if err != nil {
		return "", fmt.Errorf("fenceschema: parse template %s: %w", name, err)
	}
	var buf bytes.Buffer
	for i, it := range items {
		if i > 0 {
			buf.WriteByte('\n')
		}
		if err := tmpl.Execute(&buf, data(it)); err != nil {
			return "", fmt.Errorf("fenceschema: render %s: %w", name, err)
		}
	}
	return buf.String(), nil
}
