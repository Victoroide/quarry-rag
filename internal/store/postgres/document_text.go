package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
)

var _ domain.DocumentTextReader = (*Client)(nil)

// ReadDocumentText implements domain.DocumentTextReader. One statement reads the
// state and the text, so a deletion or a retry that commits meanwhile cannot come
// between them.
func (c *Client) ReadDocumentText(ctx context.Context, id domain.DocumentID) (domain.DocumentText, bool, error) {
	var text domain.DocumentText
	err := c.Pool.QueryRow(ctx,
		`SELECT content, COALESCE(incarnation,id)::text FROM documents WHERE id = $1 AND status = 'completed'`,
		string(id),
	).Scan(&text.Content, &text.Incarnation)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.DocumentText{}, false, nil
	case err != nil:
		return domain.DocumentText{}, false, fmt.Errorf("postgres: read document text %s: %w", id, err)
	}
	return text, true, nil
}
