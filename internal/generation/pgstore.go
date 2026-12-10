package generation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Querier is the part of pgxpool.Pool and pgx.Conn the store needs.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// PGStore calls fence.next_generation as the rubicon_gateway role.
type PGStore struct {
	db Querier
}

// NewPGStore returns a store over a pool or connection.
func NewPGStore(db Querier) *PGStore { return &PGStore{db: db} }

// NextGeneration implements Store.
func (s *PGStore) NextGeneration(ctx context.Context, replid string) (int64, error) {
	var gen int64
	if err := s.db.QueryRow(ctx, contracts.NextGenerationQuery, replid).Scan(&gen); err != nil {
		return 0, fmt.Errorf("%s: %w", contracts.FuncNextGeneration, err)
	}
	return gen, nil
}
