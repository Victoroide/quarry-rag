package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// setEmbeddedName adds the name that new vectors hold to an update of their document: the assignment
// and its argument. If the name stays the same, the update does not name the column, so that a login with
// rights on single columns needs none on it as long as no document has a name.
func setEmbeddedName(stored, name string, args []any) (assignment string, all []any) {
	if name == stored {
		return "", args
	}
	args = append(args, name)
	return fmt.Sprintf(",embedded_name=NULLIF($%d,'')", len(args)), args
}

// EmbeddedNames returns the names that the vectors of the given documents hold. A document
// whose vectors come from the text of its chunks alone has no entry.
func (c *Client) EmbeddedNames(ctx context.Context, ids []domain.DocumentID) (map[domain.DocumentID]string, error) {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = string(id)
	}
	rows, err := c.Pool.Query(ctx, `SELECT id::text,embedded_name FROM documents WHERE id=ANY($1::uuid[]) AND embedded_name IS NOT NULL`, keys)
	if err != nil {
		return nil, fmt.Errorf("postgres: read embedded names: %w", embeddedNameError(err))
	}
	names := make(map[domain.DocumentID]string)
	var id, name string
	if _, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error {
		names[domain.DocumentID(id)] = name
		return nil
	}); err != nil {
		return nil, fmt.Errorf("postgres: read embedded names: %w", embeddedNameError(err))
	}
	return names, nil
}

// embeddedNameError names the right that a login with rights on single columns lacks after an
// update. Without the name nothing can tell what the stored vectors were made from.
func embeddedNameError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateInsufficientPrivilege {
		return fmt.Errorf("the login may need SELECT (embedded_name) on documents: %w", err)
	}
	return err
}
