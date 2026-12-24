package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const sqlStateInsufficientPrivilege = "42501"

// StoredDocument is a completed document with all that a new cut of its text needs.
type StoredDocument struct {
	ID          domain.DocumentID
	Incarnation string
	DocType     string
	Collection  string
	FileType    *string
	Text        string
	// Sections holds the units of a layout PDF, which is cut from them instead of Text.
	Sections []domain.LayoutSection
	Chunks   []domain.Chunk
	digest   string
}

// chunksDigest identifies the stored chunks of the document $1.
const chunksDigest = `(SELECT encode(sha256(convert_to(COALESCE(string_agg(id::text || ':' || chunk_index::text || ':' || token_count::text || ':' ||
	encode(sha256(convert_to(text, 'UTF8')), 'hex') || ':' || COALESCE(source_line_boundaries::text, ''), ',' ORDER BY chunk_index, id), ''), 'UTF8')), 'hex')
	FROM chunks WHERE document_id=$1::uuid)`

// recutScope selects the documents of the collection $1, or of all collections when it is NULL.
const recutScope = `($1::text IS NULL OR d.collection=$1)`

// RecutDocumentIDs lists completed documents after a document ID in ascending
// order. Evaluation fixtures are left out, because a measurement compares their chunks.
func (c *Client) RecutDocumentIDs(ctx context.Context, collection *string, after string, limit int) ([]string, error) {
	rows, err := c.Pool.Query(ctx, `SELECT d.id::text FROM documents d WHERE `+eligibleDocument+` AND `+recutScope+`
		AND ($2::text='' OR d.id>NULLIF($2::text,'')::uuid) AND NOT evaluation_fixture_reserved(d.id) ORDER BY d.id LIMIT $3`, collection, after, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list stored documents: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres: list stored documents: %w", err)
	}
	return ids, nil
}

// CountUnfinishedDocuments counts the documents that wait for a worker or failed.
func (c *Client) CountUnfinishedDocuments(ctx context.Context, collection *string) (int, error) {
	var count int
	err := c.Pool.QueryRow(ctx, `SELECT count(*) FROM documents d WHERE d.status IN ('processing','failed') AND `+recutScope, collection).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("postgres: count unfinished documents: %w", err)
	}
	return count, nil
}

// LoadStoredDocument reads one completed document from a single snapshot. It
// returns nil when the document is gone, not completed or being deleted.
func (c *Client) LoadStoredDocument(ctx context.Context, id string) (*StoredDocument, error) {
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	doc := StoredDocument{ID: domain.DocumentID(id)}
	var profile *string
	var pageResults []byte
	err = tx.QueryRow(ctx, `SELECT COALESCE(d.incarnation,d.id)::text,d.doc_type,d.collection,d.file_type,d.content,`+chunksDigest+`,p.profile,p.page_results
		FROM documents d LEFT JOIN document_pdf_extractions p ON p.document_id=d.id WHERE d.id=$1::uuid AND `+eligibleDocument, id).
		Scan(&doc.Incarnation, &doc.DocType, &doc.Collection, &doc.FileType, &doc.Text, &doc.digest, &profile, &pageResults)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: load document %s: %w", id, err)
	}
	if profile != nil && *profile == domain.LayoutPDFProfile && len(pageResults) > 0 {
		var pages []domain.PDFPageResult
		if err = json.Unmarshal(pageResults, &pages); err != nil {
			return nil, fmt.Errorf("postgres: decode layout sections of document %s: %w", id, err)
		}
		doc.Sections = domain.LayoutSections(pages)
	}
	rows, err := tx.Query(ctx, `SELECT replace(id::text,'-',''),chunk_index,text,token_count,source_line_boundaries FROM chunks WHERE document_id=$1::uuid ORDER BY chunk_index,id`, id)
	if err != nil {
		return nil, fmt.Errorf("postgres: load chunks of document %s: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		chunk := domain.Chunk{DocumentID: doc.ID}
		var key string
		var boundaries pgtype.Array[pgtype.Int4]
		if err = rows.Scan(&key, &chunk.Index, &chunk.Text, &chunk.TokenCount, &boundaries); err != nil {
			return nil, fmt.Errorf("postgres: read chunk of document %s: %w", id, err)
		}
		chunk.ID = domain.ChunkID(key)
		chunk.SourceLineBoundaries = decodeSourceLineBoundaries(chunk.Text, boundaries)
		doc.Chunks = append(doc.Chunks, chunk)
	}
	return &doc, rows.Err()
}

// SameCut reports whether a new cut gives the chunks that are stored. Chunk IDs do
// not count, because an embedding input profile changes them without the text. A
// cut that records no line boundaries does not count as a change either, so that
// stored boundaries are not lost.
func (d *StoredDocument) SameCut(chunks []domain.Chunk) bool {
	return slices.EqualFunc(d.Chunks, chunks, func(stored, cut domain.Chunk) bool {
		marks := encodeSourceLineBoundaries(cut.Text, cut.SourceLineBoundaries)
		return stored.Index == cut.Index && stored.Text == cut.Text && stored.TokenCount == cut.TokenCount &&
			(marks == nil || stored.SourceLineBoundaries != nil && slices.Equal(marks, encodeSourceLineBoundaries(stored.Text, stored.SourceLineBoundaries)))
	})
}

// StoredVectors returns the vectors of the chunks at the given positions of a
// document, keyed by the text that each vector was computed for.
func (c *Client) StoredVectors(ctx context.Context, id domain.DocumentID, positions []int) (map[string][]float32, error) {
	rows, err := c.Pool.Query(ctx, `SELECT text,embedding::text FROM `+pgx.Identifier{c.vectorTargetTable()}.Sanitize()+`
		WHERE document_id=$1 AND chunk_index=ANY($2)`, string(id), positions)
	if err != nil {
		return nil, fmt.Errorf("postgres: read vectors of document %s: %w", id, err)
	}
	defer rows.Close()
	vectors := make(map[string][]float32, len(positions))
	for rows.Next() {
		var text, literal string
		if err = rows.Scan(&text, &literal); err != nil {
			return nil, fmt.Errorf("postgres: read vector of document %s: %w", id, err)
		}
		if vectors[text], err = parseVectorText(literal); err != nil {
			return nil, fmt.Errorf("postgres: read vector of document %s: %w", id, err)
		}
	}
	return vectors, rows.Err()
}

// ExchangeChunks replaces the chunks and vectors of a completed document in one
// transaction, so that a search finds either the earlier ones or the new ones. It
// reports false, and changes nothing, when the document or its chunks are no
// longer those that LoadStoredDocument read.
//
// It takes its locks in the order of a deletion and of a completion: writer gate,
// document row, vector rows, chunk rows. The first lock on the row is a key share
// lock. It keeps a deletion out while the vectors are written, which takes the
// longest, and lets a metadata change through.
func (c *Client) ExchangeChunks(ctx context.Context, doc *StoredDocument, chunks []domain.Chunk) (bool, error) {
	if c.vectorDimensions.Load() == 0 {
		return false, errors.New("postgres: an exchange of chunks needs vectors in this database")
	}
	tx, err := beginFencedWriterTx(ctx, c.Pool.BeginTx, func(ctx context.Context, tx pgx.Tx) error {
		if _, turnErr := tx.Exec(ctx, freezeTurn); turnErr != nil {
			return turnErr
		}
		return c.gateWriter(ctx, tx)
	})
	if err != nil {
		return false, err
	}
	defer rollbackFencedWriterTx(ctx, tx)

	if current, lockErr := lockStoredDocument(ctx, tx, doc, "KEY SHARE"); lockErr != nil || !current {
		return false, lockErr
	}
	// A deletion by ID reserves the document without changing its row, so only a
	// statement that starts after the lock is sure to see it.
	var reserved bool
	if err = tx.QueryRow(ctx, `SELECT document_deletion_reserved($1)`, string(doc.ID)).Scan(&reserved); err != nil {
		return false, fmt.Errorf("postgres: read document deletion: %w", err)
	}
	if reserved {
		return false, nil
	}
	if err = c.replaceVectorRows(ctx, tx, doc.ID, doc.DocType, doc.Collection, chunks); err != nil {
		return false, fmt.Errorf("postgres: exchange vectors: %w", err)
	}
	if current, lockErr := lockStoredDocument(ctx, tx, doc, "NO KEY UPDATE"); lockErr != nil || !current {
		return false, lockErr
	}
	// Another exchange of this document has committed or waits for the lock.
	var unchanged bool
	if err = tx.QueryRow(ctx, `SELECT `+chunksDigest+`=$2`, string(doc.ID), doc.digest).Scan(&unchanged); err != nil {
		return false, fmt.Errorf("postgres: compare stored chunks: %w", err)
	}
	if !unchanged {
		return false, nil
	}
	if err = replaceChunkRows(ctx, tx, doc.ID, chunks); err != nil {
		return false, fmt.Errorf("postgres: exchange chunks: %w", err)
	}
	if _, err = tx.Exec(ctx, `UPDATE documents SET chunk_count=$2,updated_at=statement_timestamp() WHERE id=$1`, string(doc.ID), len(chunks)); err != nil {
		return false, fmt.Errorf("postgres: record exchanged chunks: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("postgres: commit exchanged chunks: %w", err)
	}
	return true, nil
}

// lockStoredDocument locks the row and reports whether it is still the document that was read.
func lockStoredDocument(ctx context.Context, tx pgx.Tx, doc *StoredDocument, strength string) (current bool, err error) {
	err = tx.QueryRow(ctx, `SELECT status='completed' AND COALESCE(incarnation,id)=$2::uuid AND doc_type=$3 AND collection=$4
		FROM documents WHERE id=$1 FOR `+strength, string(doc.ID), doc.Incarnation, doc.DocType, doc.Collection).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("postgres: lock document: %w", err)
	}
	return current, nil
}

// CheckExchangeRights refuses a login that reads documents but cannot exchange
// their chunks. Otherwise it would find out after the first document is embedded.
func (c *Client) CheckExchangeRights(ctx context.Context) error {
	var missing []string
	err := c.Pool.QueryRow(ctx, `SELECT array_agg(need) FILTER (WHERE NOT held) FROM (VALUES
		('UPDATE on documents', has_column_privilege('documents','chunk_count','UPDATE') AND has_column_privilege('documents','updated_at','UPDATE')),
		('INSERT on chunks', has_any_column_privilege('chunks','INSERT')),
		('DELETE on chunks', has_table_privilege('chunks','DELETE')),
		('INSERT on the vector table', has_any_column_privilege($1::text,'INSERT')),
		('UPDATE on the vector table', has_any_column_privilege($1::text,'UPDATE')),
		('DELETE on the vector table', has_table_privilege($1::text,'DELETE'))) rights(need,held)`,
		pgx.Identifier{c.vectorTargetTable()}.Sanitize()).Scan(&missing)
	if err != nil {
		return fmt.Errorf("postgres: read the rights of the login: %w", err)
	}
	if len(missing) > 0 {
		return fmt.Errorf("postgres: the login needs %s; use the owner of the metadata schema or the login of the servers", strings.Join(missing, ", "))
	}
	return nil
}

// InactiveGenerations returns the names of the vector indexes that are being
// staged and of those that were active before.
func (c *Client) InactiveGenerations(ctx context.Context) (staged, retired []string, err error) {
	rows, err := c.Pool.Query(ctx, `SELECT name,state FROM vector_generations WHERE state<>'active' ORDER BY name`)
	if err != nil {
		return nil, nil, inactiveGenerationsError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, state string
		if err = rows.Scan(&name, &state); err != nil {
			return nil, nil, inactiveGenerationsError(err)
		}
		if state == "retired" {
			retired = append(retired, name)
		} else {
			staged = append(staged, name)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, nil, inactiveGenerationsError(err)
	}
	return staged, retired, nil
}

func inactiveGenerationsError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateInsufficientPrivilege {
		return fmt.Errorf("postgres: the login needs SELECT on the columns name and state of vector_generations: %w", err)
	}
	return fmt.Errorf("postgres: list inactive vector indexes: %w", err)
}

// VectorRows returns how many rows of the active vector table are live, and how
// many replaced ones a vacuum has not removed yet. Both are estimates of PostgreSQL.
func (c *Client) VectorRows(ctx context.Context) (live, dead int64, err error) {
	err = c.Pool.QueryRow(ctx, `SELECT COALESCE(max(n_live_tup),0),COALESCE(max(n_dead_tup),0) FROM pg_stat_all_tables WHERE relid=to_regclass($1)`,
		pgx.Identifier{c.vectorTargetTable()}.Sanitize()).Scan(&live, &dead)
	if err != nil {
		return 0, 0, fmt.Errorf("postgres: read vector table statistics: %w", err)
	}
	return live, dead, nil
}
