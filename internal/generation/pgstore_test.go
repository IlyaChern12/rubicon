package generation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

type row struct {
	v   int64
	err error
}

func (r row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	p, ok := dest[0].(*int64)
	if !ok {
		return errors.New("unexpected destination")
	}
	*p = r.v
	return nil
}

type querier struct {
	sql  string
	args []any
	r    row
}

func (q *querier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	q.sql, q.args = sql, args
	return q.r
}

func TestPGStoreQuery(t *testing.T) {
	q := &querier{r: row{v: 7}}
	g, err := NewPGStore(q).NextGeneration(context.Background(), "abc")
	if err != nil || g != 7 {
		t.Fatalf("NextGeneration = %d, %v", g, err)
	}
	if q.sql != contracts.NextGenerationQuery || len(q.args) != 1 || q.args[0] != "abc" {
		t.Fatalf("query = %q %v", q.sql, q.args)
	}
	q.r = row{err: errors.New("permission denied")}
	if _, err := NewPGStore(q).NextGeneration(context.Background(), "abc"); err == nil {
		t.Fatal("error swallowed")
	}
}
