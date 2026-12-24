package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// maxQueryFileNameBytes bounds a name that a response repeats on every chunk of
// its document. A longer name is left out, never cut, so a returned name always
// equals the one on the document routes.
const maxQueryFileNameBytes = 1024

// Visibility uses document records to determine which evidence is available.
type Visibility struct {
	Pool *Pool

	Collection string
	DocType    string
	// Subject, when set, requires every document to be readable by this principal
	// at its current incarnation. Service mode leaves it nil and reads no grant
	// relation.
	Subject *domain.Principal
	// DocumentSetID, with Subject, also requires every document to belong to
	// that live set at its current incarnation.
	DocumentSetID string
	// Metadata also requires the current metadata of every verified hit to
	// satisfy these conditions. VisibleDocumentIDs and VisibleRevisionChunks do
	// not read them, as they do not read DocType.
	Metadata []domain.MetadataCondition

	fileNames bool
}

// WithFileNames returns the same checks, which also read the stored file name of
// each verified hit.
func (v Visibility) WithFileNames() domain.EvidenceVisibility {
	v.fileNames = true
	return v
}

// readableJoin restricts the documents relation aliased d to those the principal
// may read now. The relation itself requires an active principal, a ready
// ownership row for the live incarnation and a completed document. A set also
// requires the document to belong to that live set at the same incarnation.
// documents is the position of the uuid[] argument that already holds every
// possible d.id; see candidateRestriction.
func readableJoin(subject *domain.Principal, set string, args []any, documents int) (join string, next []any) {
	if subject == nil {
		return "", args
	}
	if set == "" {
		args = append(args, subject.TenantID, subject.ID)
		return fmt.Sprintf(` JOIN grant_catalog_readable_documents g ON g.tenant_id=$%d::uuid AND g.principal_id=$%d::uuid
  AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id)`, len(args)-1, len(args)) + candidateRestriction(documents), args
	}
	args = append(args, subject.TenantID, subject.ID, set)
	return fmt.Sprintf(` JOIN grant_catalog_document_set_readable g ON g.tenant_id=$%d::uuid AND g.principal_id=$%d::uuid
  AND g.set_id=$%d::uuid AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id)`, len(args)-2, len(args)-1, len(args)) + candidateRestriction(documents), args
}

// candidateRestriction applies a statement's list of candidate documents to the
// access relation. PostgreSQL pushes this restriction into each branch of the
// relation as a primary-key lookup, while it cannot push the join condition
// g.document_id=d.id there, so the relation is read for the candidates only
// instead of for every document the principal may read. The rows are the same
// as with that list on d.id, because g.document_id=d.id. A search has its list
// nowhere else, so without this restriction it would leave the list. Zero adds
// nothing.
func candidateRestriction(documents int) string {
	if documents == 0 {
		return ""
	}
	return fmt.Sprintf(" AND g.document_id=ANY($%d::uuid[])", documents)
}

// ObserveEvidenceSnapshot records which transactions are visible before a
// search whose historical hits carry no write-time document identity.
func (v Visibility) ObserveEvidenceSnapshot(ctx context.Context) (string, error) {
	var snapshot string
	if err := v.Pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&snapshot); err != nil {
		return "", fmt.Errorf("postgres: observe evidence snapshot: %w", err)
	}
	return snapshot, nil
}

var (
	_ domain.DocumentVisibility           = Visibility{}
	_ domain.RevisionVisibility           = Visibility{}
	_ domain.EvidenceVisibility           = Visibility{}
	_ domain.EvidenceSnapshotObserver     = Visibility{}
	_ domain.SourceLineBoundaryVisibility = Visibility{}
	_ domain.FileNameVisibility           = Visibility{}
	_ domain.DocumentChangeReader         = Visibility{}
)

// VisibleEvidence checks that vector hits match current completed chunks and
// reads the current document category.
// Chunk IDs are deterministic and can recur when a document ID is reused.
// Document and chunk IDs are matched as UUIDs but returned exactly as the
// vector store spelled them, because metadata filters compare keys byte for byte.
func (v Visibility) VisibleEvidence(ctx context.Context, candidates []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	visible, _, err := v.VisibleEvidenceWithPreviews(ctx, candidates, nil)
	return visible, err
}

// VisibleEvidenceWithPreviews checks current evidence and reads previews only
// for visible probe documents using the same statement snapshot.
func (v Visibility) VisibleEvidenceWithPreviews(ctx context.Context, candidates []domain.ScoredChunk, probeIDs []string) ([]domain.ScoredChunk, map[string]string, error) {
	return v.visibleEvidenceProjection(ctx, v.Pool, candidates, probeIDs, false)
}

// VisibleEvidenceWithLineBoundaries reads the optional sidecar from the same
// row and snapshot used to verify an evidence hit.
func (v Visibility) VisibleEvidenceWithLineBoundaries(ctx context.Context, candidates []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	visible, _, err := v.visibleEvidenceProjection(ctx, v.Pool, candidates, nil, true)
	return visible, err
}

func (v Visibility) visibleEvidence(ctx context.Context, source evidenceQueryer, candidates []domain.ScoredChunk, probeIDs []string) ([]domain.ScoredChunk, map[string]string, error) {
	return v.visibleEvidenceProjection(ctx, source, candidates, probeIDs, false)
}

type evidenceQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (v Visibility) visibleEvidenceProjection(ctx context.Context, source evidenceQueryer, candidates []domain.ScoredChunk, probeIDs []string, withBoundaries bool) ([]domain.ScoredChunk, map[string]string, error) {
	probeIDs = canonicalDocumentIDs(probeIDs)
	chunkIDs := make([]string, 0, len(candidates))
	docIDs := make([]string, 0, len(candidates))
	indices := make([]int64, 0, len(candidates))
	digests := make([]string, 0, len(candidates))
	revisions := make([]string, 0, len(candidates))
	observed := make([]string, 0, len(candidates))
	attempts := make([]string, 0, len(candidates))
	vectorIncarnations := make([]string, 0, len(candidates))
	revIDs := make([]*string, 0, len(candidates))
	snapshots := make([]string, 0, len(candidates))
	input := make([]domain.ScoredChunk, 0, len(candidates))
	for _, candidate := range candidates {
		ch := candidate.Chunk
		chunkID, chunkErr := uuid.Parse(string(ch.ID))
		docID, docErr := uuid.Parse(string(ch.DocumentID))
		if chunkErr != nil || docErr != nil {
			continue
		}
		var revision string
		if value, tagged := ch.Metadata[domain.VectorRevisionKey]; tagged {
			var valid bool
			revision, valid = value.(string)
			if !valid || revision == "" {
				continue
			}
		}
		var attempt string
		if value, hasAttempt := ch.Metadata[domain.VectorAttemptKey]; hasAttempt {
			var valid bool
			attempt, valid = value.(string)
			if revision == "" || !valid || attempt == "" {
				continue
			}
		}
		var revPtr *string
		if ch.RevisionID != "" {
			revID, revErr := uuid.Parse(ch.RevisionID)
			if revErr != nil {
				continue
			}
			canonicalRev := revID.String()
			revPtr = &canonicalRev
		}
		digest := sha256.Sum256([]byte(ch.Text))
		chunkIDs, docIDs = append(chunkIDs, chunkID.String()), append(docIDs, docID.String())
		indices, digests = append(indices, int64(ch.Index)), append(digests, hex.EncodeToString(digest[:]))
		revisions = append(revisions, revision)
		observed = append(observed, candidate.ObservedIncarnation)
		attempts = append(attempts, attempt)
		vectorIncarnations = append(vectorIncarnations, ch.VectorIncarnation)
		revIDs = append(revIDs, revPtr)
		snapshots = append(snapshots, candidate.ObservedSnapshot)
		input = append(input, candidate)
	}
	var previews map[string]string
	var previewIDs []string
	if len(probeIDs) != 0 {
		previews = make(map[string]string, len(probeIDs))
		requested := make(map[string]struct{}, len(probeIDs))
		for _, id := range probeIDs {
			if parsed, err := uuid.Parse(id); err == nil {
				requested[parsed.String()] = struct{}{}
			}
		}
		for _, id := range docIDs {
			if _, ok := requested[id]; ok {
				previewIDs = append(previewIDs, id)
				delete(requested, id)
			}
		}
	}
	if len(input) == 0 {
		return input, previews, nil
	}

	join, args := readableJoin(v.Subject, v.DocumentSetID, []any{chunkIDs, docIDs, indices, digests, revisions, observed, attempts, vectorIncarnations, v.Collection, v.DocType, previewIDs, revIDs, snapshots}, 2)
	rights, err := v.Pool.tableRowRights(ctx, source)
	if err != nil {
		return nil, nil, err
	}
	projection := ""
	if rights.hits {
		projection = ", c.table_row_first, c.table_row_last, d.table_rows"
	}
	if withBoundaries {
		projection += ", c.source_line_boundaries"
	}
	if v.fileNames {
		projection += fmt.Sprintf(", CASE WHEN octet_length(d.file_name)<=%d THEN d.file_name END", maxQueryFileNameBytes)
	}
	conditions, args, err := appendMetadataPredicates(args, v.Metadata)
	if err != nil {
		return nil, nil, err
	}
	rows, err := source.Query(ctx, `
SELECT hit.ord, d.doc_type, COALESCE(d.incarnation,d.id)::text,
       CASE WHEN d.id=ANY($11::uuid[]) THEN d.content_preview END`+projection+`
FROM unnest($1::uuid[], $2::uuid[], $3::bigint[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $12::uuid[], $13::text[])
	WITH ORDINALITY AS hit(chunk_id, doc_id, idx, hash, revision, incarnation, attempt, vector_incarnation, rev_id, snapshot, ord)
JOIN chunks c ON c.id=hit.chunk_id AND c.document_id=hit.doc_id AND c.chunk_index=hit.idx
JOIN documents d ON d.id=c.document_id AND d.status='completed'`+join+`
WHERE ($9='' OR d.collection=$9) AND ($10='' OR d.doc_type=$10)
  AND (hit.incarnation='' OR hit.incarnation=COALESCE(d.incarnation,d.id)::text)
  AND ((hit.vector_incarnation='' AND NOT d.vector_incarnation_required)
       OR hit.vector_incarnation=COALESCE(d.incarnation,d.id)::text)
  AND (
    (hit.rev_id IS NOT NULL AND hit.revision='' AND hit.attempt='')
    OR
    (hit.rev_id IS NULL
     AND (CASE WHEN d.scoped_vectors THEN COALESCE(d.incarnation,d.id)::text ELSE '' END)=hit.revision
     AND COALESCE(d.vector_attempt::text,'')=hit.attempt)
  )
  AND (hit.snapshot='' OR hit.incarnation<>'' OR hit.vector_incarnation<>'' OR hit.revision<>'' OR hit.rev_id IS NOT NULL
       OR d.untagged_since IS NULL
       OR pg_visible_in_snapshot(d.untagged_since, NULLIF(hit.snapshot,'')::pg_snapshot)
       -- A visible row at or beyond the current xmax has a stamp from a logical restore.
       OR d.untagged_since >= pg_snapshot_xmax(pg_current_snapshot()))
  AND hosted_vector_revision_visible(d.id, hit.rev_id)
  AND encode(digest(convert_to(c.text, 'UTF8'), 'sha256'), 'hex')=hit.hash`+conditions+`
ORDER BY hit.ord`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("postgres: visible evidence: %w", err)
	}
	defer rows.Close()
	visible := make([]domain.ScoredChunk, 0, len(input))
	for rows.Next() {
		var ord int
		var docType, incarnation string
		var preview, fileName *string
		var boundaries pgtype.Array[pgtype.Int4]
		var first, last, total *int
		dest := []any{&ord, &docType, &incarnation, &preview}
		if rights.hits {
			dest = append(dest, &first, &last, &total)
		}
		if withBoundaries {
			dest = append(dest, &boundaries)
		}
		if v.fileNames {
			dest = append(dest, &fileName)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, fmt.Errorf("postgres: scan visible evidence: %w", err)
		}
		if preview != nil {
			previews[docIDs[ord-1]] = *preview
		}
		candidate := input[ord-1]
		candidate.ObservedIncarnation = incarnation
		candidate.Chunk.TableRows = nil
		if first != nil && last != nil && total != nil {
			candidate.Chunk.TableRows = &domain.TableRows{First: *first, Last: *last, Total: *total}
		}
		candidate.FileName = ""
		if fileName != nil {
			candidate.FileName = *fileName
		}
		if withBoundaries {
			candidate.Chunk.SourceLineBoundaries = decodeSourceLineBoundaries(candidate.Chunk.Text, boundaries)
		}
		if candidate.Chunk.Metadata["doc_type"] != docType {
			metadata := make(map[string]any, len(candidate.Chunk.Metadata)+1)
			maps.Copy(metadata, candidate.Chunk.Metadata)
			metadata["doc_type"] = docType
			candidate.Chunk.Metadata = metadata
		}
		visible = append(visible, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("postgres: visible evidence: %w", err)
	}
	return visible, previews, nil
}

// VerifyEvaluationEvidence uses the same snapshot for fixture receipts and
// chunk bodies so a concurrent delete cannot mix document incarnations.
func (v Visibility) VerifyEvaluationEvidence(ctx context.Context, receipt string, allowed []string, selected []domain.ScoredChunk) (bool, error) {
	tx, err := v.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	var owned int
	err = tx.QueryRow(ctx, `
SELECT count(*)
FROM evaluation_fixtures f
JOIN documents d ON d.id=f.active_document_id AND d.incarnation=f.incarnation
WHERE d.id=ANY($1::uuid[]) AND f.receipt=$2 AND d.collection=$3
  AND f.vector_identity IS NOT NULL`, allowed, receipt, v.Collection).Scan(&owned)
	if err != nil || owned != len(allowed) {
		return false, err
	}
	visible, _, err := v.visibleEvidence(ctx, tx, selected, nil)
	return err == nil && len(visible) == len(selected), err
}

// VisibleDocumentIDs returns the visible documents among the supplied IDs.
func (v Visibility) VisibleDocumentIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	visible := make(map[string]struct{})
	queryIDs := canonicalDocumentIDs(ids)
	if len(queryIDs) == 0 {
		return visible, nil
	}

	join, args := readableJoin(v.Subject, v.DocumentSetID, []any{queryIDs}, 1)
	query := `SELECT d.id::text FROM documents d` + join + ` WHERE d.id = ANY($1::uuid[]) AND d.status = 'completed'`
	if v.Collection != "" {
		args = append(args, v.Collection)
		query += fmt.Sprintf(` AND d.collection = $%d`, len(args))
	}
	rows, err := v.Pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: visible documents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("postgres: scan visible document: %w", err)
		}
		visible[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: visible documents: %w", err)
	}
	return visible, nil
}

// DocumentsChanged reports whether one of the documents got other chunks after the
// search that lost its hits, and is completed and within the scope now. A document
// that is gone, no longer matches or is not readable does not count, because the
// current answer is one without it. Without a snapshot nothing tells what the
// search saw, so such a document does not count either.
func (v Visibility) DocumentsChanged(ctx context.Context, lost []domain.LostDocument) (bool, error) {
	ids, snapshots := make([]string, 0, len(lost)), make([]string, 0, len(lost))
	for _, document := range lost {
		id, err := uuid.Parse(string(document.ID))
		if err != nil || document.Snapshot == "" {
			continue
		}
		ids, snapshots = append(ids, id.String()), append(snapshots, document.Snapshot)
	}
	if len(ids) == 0 {
		return false, nil
	}
	join, args := readableJoin(v.Subject, v.DocumentSetID, []any{ids, v.Collection, v.DocType, snapshots}, 1)
	conditions, args, err := appendMetadataPredicates(args, v.Metadata)
	if err != nil {
		return false, err
	}
	var changed bool
	// Every writer of chunks also writes the row of their document, which excludes
	// most documents at once. A change of the metadata writes only that row, and the
	// search did not come too early for it.
	err = v.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1
FROM unnest($1::uuid[],$4::text[]) AS hit(doc_id,snapshot)
CROSS JOIN (SELECT pg_snapshot_xmax(pg_current_snapshot())::text::bigint AS next) n
JOIN documents d ON d.id=hit.doc_id AND d.status='completed'`+join+`
WHERE ($2='' OR d.collection=$2) AND ($3='' OR d.doc_type=$3)
  AND `+writtenAfter("d")+` AND EXISTS(SELECT 1 FROM chunks c WHERE c.document_id=d.id AND `+writtenAfter("c")+`)`+conditions+`)`,
		args...).Scan(&changed)
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == sqlStateInsufficientPrivilege {
		// The check of the hits read the same rows a moment ago, so only xmin can be missing.
		warnUnreadableVersions.Do(func() {
			slog.WarnContext(ctx, "queries cannot notice documents that change while they run, because the login lacks SELECT (xmin) on documents and chunks")
		})
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("postgres: read changed documents: %w", err)
	}
	return changed, nil
}

// warnUnreadableVersions names a missing right once, not in every query.
var warnUnreadableVersions sync.Once

// writtenAfter is the condition that hit.snapshot does not see the row of the given
// relation. A snapshot holds full transaction numbers, but xmin only the lower half
// of one. The upper half follows from n.next, which is later than every row.
func writtenAfter(relation string) string {
	return `NOT pg_visible_in_snapshot((n.next-((n.next-` + relation + `.xmin::text::bigint)&4294967295))::text::xid8,hit.snapshot::pg_snapshot)`
}

// VisibleRevisionChunks filters vector hits to completed documents whose active
// hosted revision matches each candidate's revision identity.
func (v Visibility) VisibleRevisionChunks(ctx context.Context, candidates []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	if len(candidates) == 0 {
		return candidates, nil
	}
	docIDs := make([]string, 0, len(candidates))
	revIDs := make([]*string, 0, len(candidates))
	input := make([]domain.ScoredChunk, 0, len(candidates))
	for _, candidate := range candidates {
		docID, docErr := uuid.Parse(string(candidate.Chunk.DocumentID))
		if docErr != nil {
			continue
		}
		var revPtr *string
		if candidate.Chunk.RevisionID != "" {
			revID, revErr := uuid.Parse(candidate.Chunk.RevisionID)
			if revErr != nil {
				continue
			}
			canonicalRev := revID.String()
			revPtr = &canonicalRev
		}
		docIDs = append(docIDs, docID.String())
		revIDs = append(revIDs, revPtr)
		input = append(input, candidate)
	}
	if len(input) == 0 {
		return []domain.ScoredChunk{}, nil
	}
	join, args := readableJoin(v.Subject, v.DocumentSetID, []any{docIDs, revIDs, v.Collection}, 1)
	rows, err := v.Pool.Query(ctx, `
SELECT hit.ord
FROM unnest($1::uuid[], $2::uuid[]) WITH ORDINALITY AS hit(doc_id, rev_id, ord)
JOIN documents d ON d.id=hit.doc_id AND d.status='completed'`+join+`
WHERE ($3='' OR d.collection=$3)
  AND hosted_vector_revision_visible(d.id, hit.rev_id)
ORDER BY hit.ord`, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: visible revision chunks: %w", err)
	}
	defer rows.Close()
	visible := make([]domain.ScoredChunk, 0, len(input))
	for rows.Next() {
		var ord int
		if err := rows.Scan(&ord); err != nil {
			return nil, fmt.Errorf("postgres: scan visible revision chunk: %w", err)
		}
		visible = append(visible, input[ord-1])
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: visible revision chunks: %w", err)
	}
	return visible, nil
}

func canonicalDocumentIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	queryIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		parsed, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		canonical := parsed.String()
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		queryIDs = append(queryIDs, canonical)
	}
	return queryIDs
}
