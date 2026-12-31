package db

import (
	"context"
	"database/sql"
	"errors"
)

// EnsureRepository returns the repository named name. An existing row is a
// read, so a blob push or manifest commit does not open a SQLite write
// transaction just to touch the catalog. A missing name is inserted.
// CreateRepository still upserts, so two callers that both observe a miss
// converge on one row.
func EnsureRepository(ctx context.Context, q Querier, name string) (Repository, error) {
	repo, err := q.GetRepositoryByName(ctx, name)
	if err == nil {
		return repo, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Repository{}, err
	}
	repo, err = q.CreateRepository(ctx, name)
	if err == nil {
		return repo, nil
	}
	existing, readErr := q.GetRepositoryByName(ctx, name)
	if readErr == nil {
		return existing, nil
	}
	return Repository{}, err
}
