package postgres

import (
	"context"
	"errors"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
)

const (
	// contentEntry is the document that the entry of its content names. The entry goes with that document.
	contentEntry = `document_fingerprints f JOIN documents d ON d.id=f.document_id`
	// matchableEntry keeps a failed document, because the upload queues it again.
	matchableEntry = `d.content_dedup='collection' AND d.status<>'deleting'`

	// contentCopies are the stored documents, each with its own fingerprint.
	contentCopies = `documents d CROSS JOIN LATERAL (SELECT d.fingerprint) f`

	// matchableCopy leaves out failed copies, copies that are going away and copies that others may not share. It leaves
	// out evaluation fixtures, because their removal keeps the row locked while it deletes vectors elsewhere.
	matchableCopy = `d.content_dedup='collection' AND NOT d.grant_catalog_assigned AND d.status IN ('completed','processing')
		AND NOT document_deletion_reserved(d.id) AND NOT evaluation_fixture_reserved(d.id)`

	// matchedFirst prefers the copy that was completed last.
	matchedFirst = `d.status='completed' DESC,d.completed_at DESC NULLS LAST,d.id`

	// lockMatched makes the upload wait for a deletion of the document and the deletion for the upload, because every
	// deletion locks the whole row. It does not wait for a transaction that only refers to the document.
	lockMatched = ` LIMIT 1 FOR NO KEY UPDATE OF d`
)

// findSharedDocument returns the document that an upload without an ID matches: the one that the entry of its content
// names, or else another stored copy.
func findSharedDocument(ctx context.Context, tx pgx.Tx, req domain.AcceptRequest, pdfOnly bool) (id, state string, err error) {
	id, state, err = findContent(ctx, tx, req, pdfOnly, contentEntry, matchableEntry)
	if errors.Is(err, pgx.ErrNoRows) {
		return findStoredCopy(ctx, tx, req, pdfOnly)
	}
	return id, state, err
}

// findStoredCopy returns a stored copy of the content, whether or not an entry names it. The caller holds the
// admission lock, under which every document is stored, so no copy is missed.
func findStoredCopy(ctx context.Context, tx pgx.Tx, req domain.AcceptRequest, pdfOnly bool) (id, state string, err error) {
	for {
		id, state, err = findContent(ctx, tx, req, pdfOnly, contentCopies, matchableCopy)
		if err != nil {
			return "", "", err
		}
		// A deletion by ID reserves the document without changing its row. A search that waited for its lock can
		// therefore miss the reservation, and only a new statement is sure to see it.
		var reserved bool
		if readErr := tx.QueryRow(ctx, `SELECT document_deletion_reserved($1)`, id).Scan(&reserved); readErr != nil {
			return "", "", readErr
		}
		if !reserved {
			return id, state, nil
		}
	}
}

func findContent(ctx context.Context, tx pgx.Tx, req domain.AcceptRequest, pdfOnly bool, from, where string) (id, state string, err error) {
	if req.PDF != nil || pdfOnly {
		return findSharedPDF(ctx, tx, req, from, where)
	}
	err = tx.QueryRow(ctx, `SELECT d.id::text,d.status FROM `+from+`
		WHERE f.fingerprint=$1 AND d.collection=$2 AND `+where+`
		ORDER BY `+matchedFirst+lockMatched, req.Fingerprint, req.Collection).Scan(&id, &state)
	return id, state, err
}
