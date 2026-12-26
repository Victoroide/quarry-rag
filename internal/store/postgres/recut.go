package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const sqlStateInsufficientPrivilege = "42501"

// StoredDocument is a completed document with all that a new cut of its text needs.
type StoredDocument struct {
	ID          domain.DocumentID
	Incarnation string
	DocType     string
	Collection  string
	FileName    *string
	FileType    *string
	Text        string
	// EmbeddedName is the name that the stored vectors hold, as in domain.Document.
	EmbeddedName string
	// Sections holds the units of a layout PDF, which is cut from them instead of Text.
	Sections []domain.LayoutSection
	Chunks   []domain.Chunk
	// Outdated is set when the extraction version is below the current number, as in the listing.
	Outdated bool
	// TextOutdated is set when the text itself is of an older extraction or has no number. A new cut of it stays outdated.
	TextOutdated bool
	// UnknownType is set for a file type of a later release, whose rules this one does not have.
	UnknownType bool
	// RowNumbersDenied is set when the login may not both read and write the row numbers of tables. A new cut of a
	// table would fail after its embeddings are paid, or look like a change in every run.
	RowNumbersDenied bool
	// SheetLinesDenied is set when the login may not both read and write the lines of sheets, for the same reason.
	SheetLinesDenied bool
	completedAt      *time.Time
	digest           string
}

// chunksDigest identifies the stored chunks of the document $1.
const chunksDigest = `(SELECT encode(sha256(convert_to(COALESCE(string_agg(id::text || ':' || chunk_index::text || ':' || token_count::text || ':' ||
	encode(sha256(convert_to(text, 'UTF8')), 'hex') || ':' || COALESCE(source_line_boundaries::text, ''), ',' ORDER BY chunk_index, id), ''), 'UTF8')), 'hex')
	FROM chunks WHERE document_id=$1::uuid)`

// recutScope selects the documents of the collection $1, or of all collections when it is NULL.
const recutScope = `($1::text IS NULL OR d.collection=$1)`

// recutSelection selects completed documents after the ID $2, in ascending order.
// Evaluation fixtures are left out, because a measurement compares their chunks.
const recutSelection = ` FROM documents d WHERE ` + eligibleDocument + ` AND ` + recutScope + `
	AND ($2::text='' OR d.id>NULLIF($2::text,'')::uuid) AND NOT evaluation_fixture_reserved(d.id) ORDER BY d.id LIMIT $3`

// outdatedWindow is how many documents one statement examines for outdated ones, so
// that it ends within its time limit in a large store without any.
const outdatedWindow = 10_000

// RecutDocumentIDs lists completed documents after a document ID in ascending
// order, on request only those whose extraction version is below the current number
// or whose exchange in a hosted index has an open record. The latter can be current.
func (c *Client) RecutDocumentIDs(ctx context.Context, collection *string, outdated bool, after string, limit int) ([]string, error) {
	if outdated {
		return c.outdatedDocumentIDs(ctx, collection, after, limit, outdatedWindow)
	}
	rows, err := c.Pool.Query(ctx, `SELECT d.id::text`+recutSelection, collection, after, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list stored documents: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres: list stored documents: %w", err)
	}
	return ids, nil
}

func (c *Client) outdatedDocumentIDs(ctx context.Context, collection *string, after string, limit, window int) ([]string, error) {
	var ids []string
	for {
		rows, err := c.Pool.Query(ctx, `SELECT d.id::text,d.file_type,d.file_name,d.extraction_version,`+c.openExchange()+recutSelection, collection, after, window)
		if err != nil {
			return nil, fmt.Errorf("postgres: list outdated documents: %w", err)
		}
		examined := 0
		var fileType, fileName *string
		var version *int
		var open bool
		_, err = pgx.ForEachRow(rows, []any{&after, &fileType, &fileName, &version, &open}, func() error {
			examined++
			if len(ids) < limit && (open || belowVersion(version, c.readingVersion(fileType, fileName))) {
				ids = append(ids, after)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("postgres: list outdated documents: %w", err)
		}
		if len(ids) == limit || examined < window {
			return ids, nil
		}
	}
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
	var textVersion, version *int
	var textSource string
	err = tx.QueryRow(ctx, `SELECT COALESCE(d.incarnation,d.id)::text,d.doc_type,d.collection,d.file_type,d.file_name,d.content,d.completed_at,
			d.text_extraction_version,d.extraction_version,`+chunksDigest+`,p.profile,p.page_results,d.text_source,COALESCE(d.embedded_name,'')
		FROM documents d LEFT JOIN document_pdf_extractions p ON p.document_id=d.id WHERE d.id=$1::uuid AND `+eligibleDocument, id).
		Scan(&doc.Incarnation, &doc.DocType, &doc.Collection, &doc.FileType, &doc.FileName, &doc.Text, &doc.completedAt, &textVersion, &version, &doc.digest, &profile, &pageResults, &textSource, &doc.EmbeddedName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: load document %s: %w", id, embeddedNameError(err))
	}
	rules := c.readingRules(doc.FileType, doc.FileName)
	doc.Outdated = belowVersion(version, rules.Version)
	doc.TextOutdated = doc.Outdated && (belowVersion(textVersion, rules.Text) || hasReplacedLetters(doc.FileType, doc.Text))
	doc.UnknownType = !knownType(doc.FileType)
	if profile != nil && *profile == domain.LayoutPDFProfile && len(pageResults) > 0 {
		var pages []domain.PDFPageResult
		if err = json.Unmarshal(pageResults, &pages); err != nil {
			return nil, fmt.Errorf("postgres: decode layout sections of document %s: %w", id, err)
		}
		doc.Sections = domain.LayoutSections(pages)
	}
	if textSource == "ocr" {
		doc.Sections = domain.ScanSections(doc.Text)
	}
	rights, err := c.Pool.tableRowRights(ctx, tx)
	if err != nil {
		return nil, err
	}
	doc.RowNumbersDenied, doc.SheetLinesDenied = !rights.hits || !rights.writes, !rights.lineWrites
	rowColumns := `NULL::integer,NULL::integer`
	if rights.hits {
		rowColumns = `table_row_first,table_row_last`
	}
	lineColumns := `,NULL::text,NULL::integer`
	if rights.lines {
		lineColumns = `,sheet_line,sheet_line_chunk`
	}
	rows, err := tx.Query(ctx, `SELECT replace(id::text,'-',''),chunk_index,text,token_count,`+rowColumns+lineColumns+` FROM chunks WHERE document_id=$1::uuid ORDER BY chunk_index,id`, id)
	if err != nil {
		return nil, fmt.Errorf("postgres: load chunks of document %s: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		chunk := domain.Chunk{DocumentID: doc.ID}
		var key string
		var line *string
		var first, last, head *int
		if err = rows.Scan(&key, &chunk.Index, &chunk.Text, &chunk.TokenCount, &first, &last, &line, &head); err != nil {
			return nil, fmt.Errorf("postgres: read chunk of document %s: %w", id, err)
		}
		chunk.ID, chunk.SheetLine = domain.ChunkID(key), sheetLine(line, head)
		if first != nil && last != nil {
			chunk.TableRows = &domain.TableRows{First: *first, Last: *last}
		}
		doc.Chunks = append(doc.Chunks, chunk)
	}
	return &doc, rows.Err()
}

// SameCut reports whether a new cut gives the chunks that are stored. Chunk IDs do
// not count, because an embedding input profile changes them without the text. The
// name that the vectors hold is not in the chunks, so the caller compares it. Stored
// line boundaries do not count either: no cut records them any more, and they stay as
// they are. Row numbers that are missing in the store are a change, and so is another line
// of a sheet or none.
func (d *StoredDocument) SameCut(chunks []domain.Chunk) bool {
	return slices.EqualFunc(d.Chunks, chunks, func(stored, cut domain.Chunk) bool {
		return stored.Index == cut.Index && stored.Text == cut.Text && stored.TokenCount == cut.TokenCount &&
			(cut.TableRows == nil || stored.TableRows != nil && *stored.TableRows == *cut.TableRows) &&
			sameSheetLine(stored.SheetLine, cut.SheetLine)
	})
}

func sameSheetLine(a, b *domain.SheetLine) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// StoredVectors returns the vectors of the chunks at the given positions of a document, with the
// text of each, keyed by position. Chunks of one text can have several vectors, each with the line
// of another sheet.
func (c *Client) StoredVectors(ctx context.Context, id domain.DocumentID, positions []int) (map[int]domain.Chunk, error) {
	rows, err := c.Pool.Query(ctx, `SELECT chunk_index,text,embedding::text FROM `+pgx.Identifier{c.vectorTargetTable()}.Sanitize()+`
		WHERE document_id=$1 AND chunk_index=ANY($2)`, string(id), positions)
	if err != nil {
		return nil, fmt.Errorf("postgres: read vectors of document %s: %w", id, err)
	}
	defer rows.Close()
	vectors := make(map[int]domain.Chunk, len(positions))
	for rows.Next() {
		var chunk domain.Chunk
		var literal string
		if err = rows.Scan(&chunk.Index, &chunk.Text, &literal); err != nil {
			return nil, fmt.Errorf("postgres: read vector of document %s: %w", id, err)
		}
		if chunk.Embedding, err = parseVectorText(literal); err != nil {
			return nil, fmt.Errorf("postgres: read vector of document %s: %w", id, err)
		}
		vectors[chunk.Index] = chunk
	}
	return vectors, rows.Err()
}

// ExchangeChunks replaces the chunks and vectors of a completed document in one
// transaction, so that a search finds either the earlier ones or the new ones. The
// new vectors hold name, or only the text of their chunks if it is empty. The
// document also gets the current extraction version, unless its text is outdated. It
// reports false, and changes nothing, when the document or its chunks are no
// longer those that LoadStoredDocument read.
//
// It takes its locks in the order of a deletion and of a completion: writer gate,
// document row, vector rows, chunk rows. The first lock on the row is the key share
// lock of beginExchange. It keeps a deletion out while the vectors are written, which
// takes the longest, and lets a metadata change through.
//
// It uses two connections of the pool for a moment. As many calls at once as the pool
// has connections would wait for one another.
func (c *Client) ExchangeChunks(ctx context.Context, doc *StoredDocument, name string, chunks []domain.Chunk) (bool, error) {
	if c.vectorDimensions.Load() == 0 {
		return false, errors.New("postgres: an exchange of chunks needs vectors in this database")
	}
	tx, err := c.beginExchange(ctx, doc)
	if err != nil || tx == nil {
		return false, err
	}
	defer rollbackFencedWriterTx(ctx, tx)

	if err = c.replaceVectorRows(ctx, tx, doc.ID, doc.DocType, doc.Collection, chunks); err != nil {
		return false, fmt.Errorf("postgres: exchange vectors: %w", err)
	}
	if current, lockErr := lockStoredDocument(ctx, tx, doc, "NO KEY UPDATE"); lockErr != nil || !current {
		return false, lockErr
	}
	if unchanged, digestErr := sameStoredChunks(ctx, tx, doc); digestErr != nil || !unchanged {
		return false, digestErr
	}
	if err = replaceChunkRows(ctx, tx, doc.ID, chunks); err != nil {
		return false, fmt.Errorf("postgres: exchange chunks: %w", err)
	}
	tableRows, args := setTableRows(chunks, string(doc.ID), len(chunks), !doc.TextOutdated, c.extractionVersion(doc.FileType))
	embeddedName, args := setEmbeddedName(doc.EmbeddedName, name, args)
	if _, err = tx.Exec(ctx, `UPDATE documents SET chunk_count=$2`+tableRows+embeddedName+`,updated_at=statement_timestamp(),
			extraction_version=CASE WHEN $3 THEN $4 ELSE extraction_version END WHERE id=$1`, args...); err != nil {
		return false, fmt.Errorf("postgres: record exchanged chunks: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("postgres: commit exchanged chunks: %w", err)
	}
	return true, nil
}

// beginExchange starts a transaction that holds the document with a key share lock.
// It returns nil when the document is no longer the one that was read.
func (c *Client) beginExchange(ctx context.Context, doc *StoredDocument) (pgx.Tx, error) {
	tx, err := c.beginRecut(ctx)
	if err != nil {
		return nil, err
	}
	if current, holdErr := c.holdForExchange(ctx, tx, doc); holdErr != nil || !current {
		rollbackFencedWriterTx(ctx, tx)
		return nil, holdErr
	}
	return tx, nil
}

// holdForExchange takes the key share lock for tx while a second transaction holds the
// row like an update.
//
// PostgreSQL 14 to 18 can lose a key share lock. An update that moves the row to another
// page, or whose row has a large value such as a long text, lets go of the page in the
// middle. A key share lock does not conflict with it and is granted in this moment, and
// the end of the update overwrites it. A deletion then gets the document and waits for
// the vectors, while the exchange waits for the document. While the second transaction
// has its lock, no update is in the middle, and each later one takes the key share lock
// over to the new version of the row.
//
// The second transaction waits in line with the updates, so the exchange gets its turn
// however many there are. tx has no lock on the row meanwhile. Otherwise a deletion that is
// next in line would wait for tx, and the second transaction for the deletion.
func (c *Client) holdForExchange(ctx context.Context, tx pgx.Tx, doc *StoredDocument) (current bool, err error) {
	second, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("postgres: begin the lock on the document: %w", err)
	}
	defer rollbackFencedWriterTx(ctx, second)
	if current, err = lockStoredDocument(ctx, second, doc, "NO KEY UPDATE"); err != nil || !current {
		return false, err
	}
	if current, err = holdStoredDocument(ctx, tx, doc, "KEY SHARE"); err != nil || !current {
		return false, err
	}
	// If the session ended too early, an update can have been in the middle again, so this error counts.
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err = second.Rollback(rollbackCtx); err != nil {
		return false, fmt.Errorf("postgres: end the lock on the document: %w", err)
	}
	return true, nil
}

// MarkCurrent records that the stored chunks are those of the current rules, after a
// new cut gave the same ones. A text that is outdated itself keeps its number, and so
// does a document of a newer release. It reports false like ExchangeChunks.
func (c *Client) MarkCurrent(ctx context.Context, doc *StoredDocument) (bool, error) {
	tx, err := c.beginRecut(ctx)
	if err != nil {
		return false, err
	}
	defer rollbackFencedWriterTx(ctx, tx)

	if current, lockErr := holdStoredDocument(ctx, tx, doc, "NO KEY UPDATE"); lockErr != nil || !current {
		return false, lockErr
	}
	if unchanged, digestErr := sameStoredChunks(ctx, tx, doc); digestErr != nil || !unchanged {
		return false, digestErr
	}
	// The answers stay the same, so updated_at does too.
	if _, err = tx.Exec(ctx, `UPDATE documents SET extraction_version=$2
		WHERE id=$1 AND $3 AND (extraction_version IS NULL OR extraction_version<$2)`, string(doc.ID), c.extractionVersion(doc.FileType), !doc.TextOutdated); err != nil {
		return false, fmt.Errorf("postgres: record extraction version: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("postgres: commit extraction version: %w", err)
	}
	return true, nil
}

// beginRecut starts a transaction that writes chunks. It fails while writers are frozen.
func (c *Client) beginRecut(ctx context.Context) (pgx.Tx, error) {
	return beginFencedWriterTx(ctx, c.Pool.BeginTx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, freezeTurn); err != nil {
			return err
		}
		return c.gateWriter(ctx, tx)
	})
}

// holdStoredDocument takes the first lock on the row, and also reports false when a
// deletion has begun. A deletion by ID reserves the document without changing its
// row, so only a statement that starts after the lock is sure to see it.
func holdStoredDocument(ctx context.Context, tx pgx.Tx, doc *StoredDocument, strength string) (current bool, err error) {
	if current, err = lockStoredDocument(ctx, tx, doc, strength); err != nil || !current {
		return false, err
	}
	var reserved bool
	if err = tx.QueryRow(ctx, `SELECT document_deletion_reserved($1)`, string(doc.ID)).Scan(&reserved); err != nil {
		return false, fmt.Errorf("postgres: read document deletion: %w", err)
	}
	return !reserved, nil
}

// sameStoredChunks compares the chunks after the lock on the document, because
// another command can have exchanged them since they were read.
func sameStoredChunks(ctx context.Context, tx pgx.Tx, doc *StoredDocument) (same bool, err error) {
	if err = tx.QueryRow(ctx, `SELECT `+chunksDigest+`=$2`, string(doc.ID), doc.digest).Scan(&same); err != nil {
		return false, fmt.Errorf("postgres: compare stored chunks: %w", err)
	}
	return same, nil
}

// lockStoredDocument locks the row and reports whether it is still the document that
// was read. A later completion can have stored another text for it, and another command
// vectors with another name.
func lockStoredDocument(ctx context.Context, tx pgx.Tx, doc *StoredDocument, strength string) (current bool, err error) {
	err = tx.QueryRow(ctx, `SELECT status='completed' AND COALESCE(incarnation,id)=$2::uuid AND doc_type=$3 AND collection=$4 AND completed_at IS NOT DISTINCT FROM $5
			AND COALESCE(embedded_name,'')=$6
		FROM documents WHERE id=$1 FOR `+strength, string(doc.ID), doc.Incarnation, doc.DocType, doc.Collection, doc.completedAt, doc.EmbeddedName).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("postgres: lock document: %w", err)
	}
	return current, nil
}

// CheckExchangeRights refuses a login that reads documents but cannot exchange
// their chunks, and a pool with one connection. Otherwise the command would find out
// after the first document is embedded. With names, the exchanges can also change the
// name that the vectors of a document hold.
func (c *Client) CheckExchangeRights(ctx context.Context, names bool) error {
	if c.Pool.Config().MaxConns < 2 {
		return errors.New("postgres: an exchange needs two connections; set pool_max_conns in DATABASE_URL to 2 or more")
	}
	var missing []string
	err := c.Pool.QueryRow(ctx, `SELECT array_agg(need) FILTER (WHERE NOT held) FROM (VALUES
		('UPDATE on documents', has_column_privilege('documents','chunk_count','UPDATE') AND has_column_privilege('documents','updated_at','UPDATE')
			AND has_column_privilege('documents','extraction_version','UPDATE')),
		('UPDATE (embedded_name) on documents', NOT $2::boolean OR has_column_privilege('documents','embedded_name','UPDATE')),
		('INSERT on chunks', has_any_column_privilege('chunks','INSERT')),
		('DELETE on chunks', has_table_privilege('chunks','DELETE')),
		('INSERT on the vector table', has_any_column_privilege($1::text,'INSERT')),
		('UPDATE on the vector table', has_any_column_privilege($1::text,'UPDATE')),
		('DELETE on the vector table', has_table_privilege($1::text,'DELETE'))) rights(need,held)`,
		pgx.Identifier{c.vectorTargetTable()}.Sanitize(), names).Scan(&missing)
	if err != nil {
		return fmt.Errorf("postgres: read the rights of the login: %w", err)
	}
	return missingRights(missing)
}

func missingRights(missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("postgres: the login needs %s; use the owner of the metadata schema or the login of the servers", strings.Join(missing, ", "))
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
