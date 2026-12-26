package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const sqlStateUndefinedColumn = "42703"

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

// ErrEmbeddedNameDenied means that the login may not read which name the vectors of a document hold.
var ErrEmbeddedNameDenied = errors.New("the login may need SELECT (embedded_name) on documents")

// EmbeddedNames returns the names that the vectors of the given documents hold. A document
// whose vectors come from the text of its chunks alone has no entry. Before migration 059 no
// document has one.
func (c *Client) EmbeddedNames(ctx context.Context, ids []domain.DocumentID) (map[domain.DocumentID]string, error) {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = string(id)
	}
	names := make(map[domain.DocumentID]string)
	rows, err := c.Pool.Query(ctx, `SELECT id::text,embedded_name FROM documents WHERE id=ANY($1::uuid[]) AND embedded_name IS NOT NULL`, keys)
	if err == nil {
		var id, name string
		_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error {
			names[domain.DocumentID(id)] = name
			return nil
		})
	}
	if err != nil && !hasSQLState(err, sqlStateUndefinedColumn) {
		return nil, fmt.Errorf("postgres: read embedded names: %w", embeddedNameError(err))
	}
	return names, nil
}

// embeddedNameError names the right that a login with rights on single columns lacks after an
// update. Without the name nothing can tell what the stored vectors were made from.
func embeddedNameError(err error) error {
	if deniedOn(err, "documents") {
		return fmt.Errorf("%w: %w", ErrEmbeddedNameDenied, err)
	}
	return err
}

// deniedOn reports whether a right on the given table is missing. PostgreSQL names the table only in the
// message, in every language.
func deniedOn(err error, table string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlStateInsufficientPrivilege &&
		slices.Contains(strings.FieldsFunc(pgErr.Message, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }), table)
}

func hasSQLState(err error, state string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == state
}

// ErrNamesNotWritable means that the login may not store which name the vectors of a document hold.
var ErrNamesNotWritable = errors.New("the login may not store the names of documents, so each upload would fail; the owner of the metadata schema allows it with GRANT SELECT (embedded_name), UPDATE (embedded_name) ON documents, or set EMBEDDING_CONTEXT=none")

// CheckNameWriter refuses a login that cannot store names. Its uploads would fail after their
// embeddings are paid.
func (c *Client) CheckNameWriter(ctx context.Context) error {
	var allowed bool
	if err := c.Pool.QueryRow(ctx, `SELECT has_column_privilege('documents','embedded_name','UPDATE')`).Scan(&allowed); err != nil {
		return fmt.Errorf("postgres: read the right to store names: %w", err)
	}
	if !allowed {
		return fmt.Errorf("postgres: %w", ErrNamesNotWritable)
	}
	return nil
}

// CountNamedDocuments counts the completed documents whose vectors hold a name.
func (c *Client) CountNamedDocuments(ctx context.Context) (count int, err error) {
	err = c.Pool.QueryRow(ctx, `SELECT count(*) FROM documents d WHERE `+eligibleDocument+` AND d.embedded_name IS NOT NULL`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("postgres: count documents with names in their vectors: %w", embeddedNameError(err))
	}
	return count, nil
}
