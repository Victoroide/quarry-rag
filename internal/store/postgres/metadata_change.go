package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// sqlStateQueryCanceled reports a statement that reached its time limit.
const sqlStateQueryCanceled = "57014"

// freezeTurn lets a waiting freeze go first. A freeze holds the admission lock while it waits for the writers that
// passed the writer gate before it. A later writer waits for that lock too, gives it back at once and holds up no
// upload.
var freezeTurn = fmt.Sprintf(`SAVEPOINT turn; SELECT pg_advisory_xact_lock_shared(%d); ROLLBACK TO SAVEPOINT turn; RELEASE SAVEPOINT turn`, ingestAdmissionLock)

// The lock timeout applies to each lock, and a change that queues behind another one takes two locks on the row.
// The statement timeout limits both together.
var metadataChangeSetup = `SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '5500ms'; ` + freezeTurn

// metadataChangePart gives metadata changes one of four pooled connections. A
// change that finds none free waits up to metadataChangeWait for its turn.
const (
	metadataChangePart = 4
	metadataChangeWait = 5 * time.Second
)

// changedMetadata is the metadata after a change. PostgreSQL merges the fields, so a number that the change does
// not name keeps every digit.
const changedMetadata = `((` + metadataColumn + ` - $2::text[]) || $3::jsonb)`

var _ domain.DocumentMetadataChanger = (*Client)(nil)

// ChangeDocumentMetadata implements domain.DocumentMetadataChanger. Writers must be open, as for an upload. It
// changes only the metadata column, and it takes its locks in the order of an upload: writer gate, then document.
func (c *Client) ChangeDocumentMetadata(ctx context.Context, id domain.DocumentID, change domain.DocumentMetadataChange) (domain.ChangedDocumentMetadata, error) {
	var none domain.ChangedDocumentMetadata
	remove, set := change.Remove, []byte(`{}`)
	if remove == nil {
		remove = []string{} // Removing NULL would make the whole value NULL.
	}
	if len(change.Set) != 0 {
		var err error
		if set, err = json.Marshal(change.Set); err != nil {
			return none, fmt.Errorf("encode metadata change: %w", err)
		}
	}
	waiting, cancel := context.WithTimeout(ctx, metadataChangeWait)
	defer cancel()
	if err := c.metadataChanges.take(waiting); err != nil {
		if ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", domain.ErrDocumentBusy, err)
		}
		return none, err
	}
	defer c.metadataChanges.giveBack()
	tx, err := beginFencedWriterTx(ctx, c.Pool.BeginTx, func(ctx context.Context, tx pgx.Tx) error {
		if _, setupErr := tx.Exec(ctx, metadataChangeSetup); setupErr != nil {
			return setupErr
		}
		return c.gateWriter(ctx, tx)
	})
	if err != nil {
		return none, documentLockError(err)
	}
	defer rollbackFencedWriterTx(ctx, tx)

	var result domain.ChangedDocumentMetadata
	var status string
	// This lock does not block a worker that inserts chunks for the document.
	err = tx.QueryRow(ctx, `SELECT status, COALESCE(incarnation,id)::text, `+metadataColumn+`
		FROM documents WHERE id=$1 FOR NO KEY UPDATE`, string(id)).
		Scan(&status, &result.Incarnation, (*[]byte)(&result.Metadata))
	switch {
	case errors.Is(err, pgx.ErrNoRows), err == nil && status == "deleting":
		return none, domain.ErrDocumentNotFound
	case err != nil:
		return none, fmt.Errorf("lock document: %w", documentLockError(err))
	case change.Incarnation != "" && change.Incarnation != result.Incarnation:
		return none, domain.ErrDeletionPreconditionFailed
	}
	// A deletion reserves the document without changing its row. The statement that waited for the lock can
	// therefore miss the reservation, and only a new one is sure to see it.
	var reserved bool
	if err = tx.QueryRow(ctx, `SELECT document_deletion_reserved($1)`, string(id)).Scan(&reserved); err != nil {
		return none, fmt.Errorf("read document deletion: %w", documentLockError(err))
	}
	if reserved {
		return none, domain.ErrDocumentDeletionOpen
	}

	// The text is compared, because equal numbers such as 1 and 1.0 can differ in their digits.
	err = tx.QueryRow(ctx, `UPDATE documents SET metadata=`+changedMetadata+`
		WHERE id=$1 AND metadata::text IS DISTINCT FROM `+changedMetadata+`::text RETURNING metadata`, string(id), remove, set).
		Scan((*[]byte)(&result.Metadata))
	if errors.Is(err, pgx.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return none, fmt.Errorf("change document metadata: %w", documentLockError(err))
	}
	if change.Accept != nil {
		var metadata map[string]any
		if err = decodeMetadata(result.Metadata, &metadata); err != nil {
			return none, fmt.Errorf("decode changed metadata: %w", err)
		}
		if refused := change.Accept(metadata); refused != nil {
			return none, refused
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return none, fmt.Errorf("commit metadata change: %w", err)
	}
	result.Written = true
	return result, nil
}

// documentLockError reports a lock that another transaction kept for too long as domain.ErrDocumentBusy.
func documentLockError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == sqlStateLockNotAvailable || pgErr.Code == sqlStateQueryCanceled) {
		return fmt.Errorf("%w: %w", domain.ErrDocumentBusy, err)
	}
	return err
}
