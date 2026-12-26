package postgres

import (
	"context"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
)

// ProcessingIncarnations returns the incarnations of those documents that exist and are neither completed nor failed.
func (c *Client) ProcessingIncarnations(ctx context.Context, ids []domain.DocumentID) ([]string, error) {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = string(id)
	}
	rows, err := c.Pool.Query(ctx, `SELECT COALESCE(incarnation,id)::text FROM documents
		WHERE id=ANY($1::uuid[]) AND status='processing'`, keys)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
