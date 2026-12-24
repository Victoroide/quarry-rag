package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const maxExactScopeLimit = 100000

// listedExactScopeMax is the number of matching chunks up to which searchListed
// uses exactSQL. Above it rankedSQL is exact too, up to listedRankedScopeMax
// chunks, and faster.
const listedExactScopeMax = 10000

// listedRankedScopeMax is the number of matching chunks up to which such a search is
// exact. The time grows with the number. With 250,000 of 1,000,000 chunks the
// vector index was no faster and missed hits.
const listedRankedScopeMax = 250000

// listedCandidates is the number of matching chunks that a search through the
// vector index takes from it and ranks again. With 2,000 of them some
// questions about another subject than the documents got three to six of ten hits.
const listedCandidates = 5000

// A label with at least coveringPart chunks for each one outside it covers the
// store. That is 95 percent of all chunks. Its search is like one without a filter
// and uses the vector index, as long as at most coveredOutsideMax chunks are outside.
const (
	coveringPart      = 19
	coveredOutsideMax = 50000
)

// indexCandidates is the number of chunks that the vector index looks at for a
// search without a filter. With the default of pgvector, 40, it missed one of
// five near chunks in a store of 100,000. It is also the most that pgvector allows.
const indexCandidates = 1000

// The vector index can miss a whole group of near chunks: when the store has
// separate subjects, few of its links lead from one to another. A search for the
// whole store therefore compares the question with missedSample chunks too. If at
// least missedLeast of them are nearer than the missedRank-th found, but not among
// those, there is such a gap. A single one is mostly a chunk without links. Larger
// numbers find more gaps, but these already make a search up to one and a half
// times as long.
const (
	missedSample = 600
	missedRank   = 500
	missedLeast  = 2
)

// efConstruction is the number of chunks that the vector index looks at to link a new
// one. With 64, the default of pgvector, some builds left a few dozen chunks with
// hardly a link from the others. A search then missed them, and often without a sign
// in the sample. With 128 this did not happen. An index that exists keeps its number.
const efConstruction = 128

// broadSearchPart gives searches of more than listedExactScopeMax chunks, all
// searches with grants and all work that reads the metadata of documents for a
// filter one of two pooled connections. With 16 connections, long searches were as
// fast together as without a limit.
const broadSearchPart = 2

// beginSearchSQL opens the transaction of a search. From the sixth call on a
// connection the server could otherwise reuse one plan for all values. That plan
// converts the question from text again for every chunk that it ranks, which takes
// many times longer than the distance itself.
const beginSearchSQL = `begin read only;
SET LOCAL plan_cache_mode = force_custom_plan`

// beginProbedSearchSQL is beginSearchSQL for a search that counts before it ranks,
// so that both statements see the same chunks.
const beginProbedSearchSQL = `begin isolation level repeatable read read only;
SET LOCAL plan_cache_mode = force_custom_plan`

// beginListedSearchSQL opens the transaction of searchListed. Parallel workers
// need shared memory, of which a container has 64 MB unless it is given more: with
// many searches at once some failed for lack of it.
const beginListedSearchSQL = beginProbedSearchSQL + `;
SET LOCAL max_parallel_workers_per_gather = 0`

// rankedSettingsSQL precedes rankedSQL. Compiling the statement takes longer than
// it saves.
const rankedSettingsSQL = `SET LOCAL jit = off`

// nearestSettingsSQL precedes a search for listedCandidates. Without a sort only
// the vector index can order the chunks, so every plan uses it, whatever the
// statistics say. The index then visits up to 100,000 chunks, or more if the
// server allows it, until it has enough that match.
const nearestSettingsSQL = `SET LOCAL jit = off;
SET LOCAL enable_sort = off;
SET LOCAL hnsw.iterative_scan = relaxed_order;
SET LOCAL hnsw.ef_search = 1000;
SELECT set_config('hnsw.max_scan_tuples', greatest(NULLIF(current_setting('hnsw.max_scan_tuples', true), '')::int, 100000)::text, true),
 set_config('hnsw.scan_mem_multiplier', greatest(NULLIF(current_setting('hnsw.scan_mem_multiplier', true), '')::float8, 16)::text, true)`

// indexOrderSQL precedes a statement of searchSQL. The index returns the chunks
// in order and looks for more until the limit is reached.
const indexOrderSQL = `SET LOCAL hnsw.iterative_scan = strict_order`

// wideIndexSQL is indexOrderSQL for indexCandidates. PostgreSQL takes so many for
// expensive and would read every chunk instead, so the settings keep it on the
// vector index. A number that the operator has set in the database counts.
var wideIndexSQL = fmt.Sprintf(`SET LOCAL jit = off;
SET LOCAL enable_seqscan = off;
SET LOCAL enable_sort = off;
%s;
SELECT set_config('hnsw.ef_search', CASE WHEN coalesce(current_setting('hnsw.ef_search', true), '') IN ('', '40') THEN '%d' ELSE current_setting('hnsw.ef_search') END, true)`, indexOrderSQL, indexCandidates)

// enterIndexSQL precedes storeSQL, and leaveIndexSQL takes its settings back.
var enterIndexSQL = `SAVEPOINT before_index;
` + wideIndexSQL

const leaveIndexSQL = `ROLLBACK TO SAVEPOINT before_index`

// beginStoreSearchSQL opens the transaction of a search that will probably use
// storeSQL. The settings come along, which saves a round trip.
var beginStoreSearchSQL = beginListedSearchSQL + `;
` + enterIndexSQL

// SearchStrategy identifies the execution strategy selected by pgvector search.
type SearchStrategy string

// Supported pgvector search strategies.
const (
	SearchStrategyExact SearchStrategy = "exact"
	SearchStrategyHNSW  SearchStrategy = "hnsw"
	SearchStrategyProbe SearchStrategy = "probe"
)

// SearchStatus classifies the completion state of a pgvector search.
type SearchStatus string

// Supported pgvector search outcome statuses.
const (
	SearchStatusOK       SearchStatus = "ok"
	SearchStatusPartial  SearchStatus = "partial"
	SearchStatusTimeout  SearchStatus = "timeout"
	SearchStatusCanceled SearchStatus = "canceled"
	SearchStatusError    SearchStatus = "error"
)

// SearchReport summarizes the strategy and completion status of a pgvector query.
type SearchReport struct {
	Strategy       SearchStrategy
	Status         SearchStatus
	ProbeAttempted bool // The count statement was attempted.
	Probed         bool // The count statement succeeded.
	Candidates     int  // Counted up to one more than a limit. Valid only if Probed is true.
}

// VectorOption customizes pgvector VectorStore behavior.
type VectorOption func(*VectorStore)

// WithExactScopeMax enables exact cosine search for queries with grants whose
// matching completed chunk count does not exceed limit. Zero disables it. A
// filter without grants does not follow it: its limit is always
// listedRankedScopeMax.
func WithExactScopeMax(limit int) VectorOption {
	return func(s *VectorStore) { s.exactScopeMax = limit }
}

// VectorStore searches pgvector embeddings committed with document completion.
type VectorStore struct {
	client        *Client
	dimensions    int
	exactScopeMax int
	table         string
	words         *ChunkWords // nil when the words of chunks are not stored
}

var (
	_ domain.VectorStore                      = (*VectorStore)(nil)
	_ domain.FilteredVectorStoreWithExactness = (*VectorStore)(nil)
	_ domain.VectorDeleter                    = (*VectorStore)(nil)
	_ domain.TransactionalVectorStore         = (*VectorStore)(nil)
)

// VectorDimensionError reports a vector table of another size than configured.
type VectorDimensionError struct {
	Stored     int
	Configured int
}

func (e *VectorDimensionError) Error() string {
	return fmt.Sprintf("embedding dimension mismatch: existing %d, configured %d", e.Stored, e.Configured)
}

// checkVectorDimensions compares the embedding column with the configuration.
func checkVectorDimensions(vectorType bool, stored, configured int) error {
	if !vectorType {
		return errors.New("the embedding column is not a pgvector vector")
	}
	if stored != configured {
		return &VectorDimensionError{Stored: stored, Configured: configured}
	}
	return nil
}

// NewVectorStore validates or initializes the optional schema under the migration advisory lock.
// The client must have applied its base migrations before calling this function.
// Job completion writes to the fixed chunk_vectors table.
func NewVectorStore(ctx context.Context, client *Client, dimensions int, opts ...VectorOption) (*VectorStore, error) {
	store, err := CreateGenerationVectorStore(ctx, client, dimensions, LegacyGeneration, opts...)
	if err != nil {
		return nil, err
	}
	store.RouteCompletion()
	return store, nil
}

// CreateGenerationVectorStore creates the vector table of a generation and
// returns a store over it. It never changes where this process completes jobs.
func CreateGenerationVectorStore(ctx context.Context, client *Client, dimensions int, generation string, opts ...VectorOption) (*VectorStore, error) {
	store, err := vectorStore(client, dimensions, generation, opts)
	if err != nil {
		return nil, err
	}
	if err = client.initVectors(ctx, dimensions, store.table); err != nil {
		return nil, fmt.Errorf("postgres: initialize vectors: %w", err)
	}
	if store.words != nil {
		if wordsErr := store.words.Create(ctx); wordsErr != nil {
			return nil, wordsErr
		}
	}
	if indexErr := store.EnsureExactScopeIndexes(ctx); indexErr != nil {
		return nil, indexErr
	}
	return store, nil
}

func vectorStore(client *Client, dimensions int, generation string, opts []VectorOption) (*VectorStore, error) {
	if !ValidGenerationName(generation) {
		return nil, fmt.Errorf("postgres: invalid vector generation %q", generation)
	}
	if _, err := ValidateVectorDimensions(dimensions); err != nil {
		return nil, err
	}
	store := &VectorStore{client: client, dimensions: dimensions, table: VectorTable(generation)}
	for _, opt := range opts {
		if opt != nil {
			opt(store)
		}
	}
	if store.exactScopeMax < 0 || store.exactScopeMax > maxExactScopeLimit {
		return nil, fmt.Errorf("postgres: exact scope limit must be between 0 and %d", maxExactScopeLimit)
	}
	return store, nil
}

// EnsureExactScopeIndexes prepares the indexes required by enabled exact search.
func (s *VectorStore) EnsureExactScopeIndexes(ctx context.Context) error {
	if s.exactScopeMax == 0 {
		return nil
	}
	if err := s.client.ensureExactScopeIndexes(ctx, s.table); err != nil {
		return fmt.Errorf("postgres: ensure exact-scope indexes: %w", err)
	}
	return nil
}

// ValidateVectorDimensions returns the bounded dimension supported by the pgvector index.
func ValidateVectorDimensions(dimensions int) (int32, error) {
	if dimensions < 1 || dimensions > domain.MaxPGVectorDimensions {
		return 0, fmt.Errorf("postgres: vector dimensions must be between 1 and %d", domain.MaxPGVectorDimensions)
	}
	return int32(dimensions), nil
}

// OpenGenerationVectorStore returns a store over an existing generation table
// without creating or altering any schema.
func OpenGenerationVectorStore(ctx context.Context, client *Client, dimensions int, generation string, opts ...VectorOption) (*VectorStore, error) {
	store, err := vectorStore(client, dimensions, generation, opts)
	if err != nil {
		return nil, err
	}
	table := store.table
	var stored int
	var vectorType bool
	err = client.Pool.QueryRow(ctx, `SELECT atttypmod, atttypid = to_regtype('vector') FROM pg_attribute WHERE attrelid = to_regclass(format('%I.%I', current_schema(), $1::text)) AND attname = 'embedding' AND NOT attisdropped`, table).Scan(&stored, &vectorType)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("postgres: vector table %q does not exist", table)
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: inspect vector table %q: %w", table, err)
	}
	if sizeErr := checkVectorDimensions(vectorType, stored, dimensions); sizeErr != nil {
		return nil, fmt.Errorf("%w: postgres: %w", ErrGenerationDrift, sizeErr)
	}
	if layoutErr := validateVectorLayoutSchema(ctx, client.Pool, table); layoutErr != nil {
		return nil, layoutErr
	}
	if store.words != nil {
		if wordsErr := store.words.Check(ctx); wordsErr != nil {
			return nil, wordsErr
		}
	}
	return store, nil
}

// RouteCompletion makes job completion write embeddings to this store's table, and
// words if the store keeps them.
func (s *VectorStore) RouteCompletion() {
	table := s.table
	s.client.vectorTable.Store(&table)
	s.client.vectorDimensions.Store(int64(s.dimensions))
	s.client.chunkWords.Store(s.words)
}

func (c *Client) vectorTargetTable() string {
	if table := c.vectorTable.Load(); table != nil {
		return *table
	}
	return VectorTable(LegacyGeneration)
}

func (c *Client) initVectors(ctx context.Context, dimensions int, table string) error {
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout = 0; SET LOCAL lock_timeout = 0`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '15s'`); err != nil {
		return err
	}
	if extensionErr := ensureVectorExtension(ctx, tx); extensionErr != nil {
		return extensionErr
	}
	const relation = `to_regclass(format('%I.%I', current_schema(), $1::text))`
	var exists bool
	if relationErr := tx.QueryRow(ctx, `SELECT `+relation+` IS NOT NULL`, table).Scan(&exists); relationErr != nil {
		return relationErr
	}
	if !exists {
		if createErr := createVectorTable(ctx, tx, dimensions, table); createErr != nil {
			return createErr
		}
	}
	var storedDimensions int
	var vectorType bool
	if dimensionErr := tx.QueryRow(ctx, `SELECT atttypmod, atttypid=to_regtype('vector')
		FROM pg_attribute WHERE attrelid=`+relation+`
		AND attname='embedding' AND NOT attisdropped`, table).Scan(&storedDimensions, &vectorType); dimensionErr != nil {
		return dimensionErr
	}
	if sizeErr := checkVectorDimensions(vectorType, storedDimensions, dimensions); sizeErr != nil {
		return sizeErr
	}
	if layoutErr := validateVectorLayoutSchema(ctx, tx, table); layoutErr != nil {
		return layoutErr
	}
	if indexErr := ensureVectorIndexes(ctx, tx, table); indexErr != nil {
		return indexErr
	}
	return tx.Commit(ctx)
}

func ensureVectorExtension(ctx context.Context, tx pgx.Tx) error {
	const versionQuery = `SELECT extversion FROM pg_extension WHERE extname='vector'`
	var version string
	err := tx.QueryRow(ctx, versionQuery).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err = tx.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, versionQuery).Scan(&version)
	}
	if err != nil {
		return err
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return fmt.Errorf("unrecognized pgvector version")
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 0 || (major == 0 && minor < 8) {
		return fmt.Errorf("pgvector 0.8 or later is required")
	}
	return nil
}

func createVectorTable(ctx context.Context, tx pgx.Tx, dimensions int, table string) error {
	schema := fmt.Sprintf(`CREATE TABLE %s (
  chunk_id TEXT PRIMARY KEY,
  document_id UUID NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  chunk_index INTEGER NOT NULL,
  doc_type TEXT NOT NULL,
  collection TEXT NOT NULL DEFAULT '',
  text TEXT NOT NULL,
  kind TEXT,
  quality TEXT,
  token_count INTEGER NOT NULL,
  embedding vector(%d) NOT NULL,
  pages INTEGER[] CONSTRAINT quarry_layout_pages_check
    CHECK (pages IS NULL OR (cardinality(pages) BETWEEN 1 AND %d AND array_ndims(pages) = 1 AND array_lower(pages, 1) = 1)),
  table_ids TEXT[] CONSTRAINT quarry_layout_table_ids_check
    CHECK (table_ids IS NULL OR (cardinality(table_ids) BETWEEN 1 AND %d AND array_ndims(table_ids) = 1 AND array_lower(table_ids, 1) = 1)),
  row_ids TEXT[] CONSTRAINT quarry_layout_row_ids_check
    CHECK (row_ids IS NULL OR (cardinality(row_ids) BETWEEN 1 AND %d AND array_ndims(row_ids) = 1 AND array_lower(row_ids, 1) = 1))
 )`, pgx.Identifier{table}.Sanitize(), dimensions, domain.MaxPDFPages, domain.MaxLayoutProvenanceIDs, domain.MaxLayoutProvenanceIDs)
	_, err := tx.Exec(ctx, schema)
	return err
}

func ensureVectorIndexes(ctx context.Context, tx pgx.Tx, table string) error {
	embeddingIndex, documentIndex, collectionIndex := "idx_"+table+"_embedding", "idx_"+table+"_document_id", "idx_"+table+"_collection"
	const check = `WITH expected(index_name, access_method, column_name, operator_class) AS (
		VALUES ($2::text,'hnsw','embedding','vector_cosine_ops'),
		       ($3::text,'btree','document_id','uuid_ops'),
		       ($4::text,'btree','collection','text_ops')
	)
	SELECT count(*) = (SELECT count(*) FROM expected)
	FROM pg_index i JOIN pg_class idx ON idx.oid=i.indexrelid
	JOIN pg_am am ON am.oid=idx.relam
	JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[0]
	JOIN pg_opclass op ON op.oid=i.indclass[0]
	JOIN expected e ON (idx.relname,am.amname,a.attname,op.opcname) =
		(e.index_name,e.access_method,e.column_name,e.operator_class)
	WHERE i.indrelid=to_regclass(format('%I.%I',current_schema(),$1::text))
	  AND i.indisvalid AND i.indisready AND i.indislive AND i.indnatts=1
	  AND i.indpred IS NULL AND i.indexprs IS NULL`
	var prepared bool
	if err := tx.QueryRow(ctx, check, table, embeddingIndex, documentIndex, collectionIndex).Scan(&prepared); err != nil || prepared {
		return err
	}
	quoted := pgx.Identifier{table}.Sanitize()
	indexes := fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s USING hnsw (embedding vector_cosine_ops) WITH (ef_construction = %d);
 CREATE INDEX IF NOT EXISTS %s ON %s(document_id);
 CREATE INDEX IF NOT EXISTS %s ON %s(collection)`,
		pgx.Identifier{embeddingIndex}.Sanitize(), quoted, efConstruction,
		pgx.Identifier{documentIndex}.Sanitize(), quoted,
		pgx.Identifier{collectionIndex}.Sanitize(), quoted)
	if _, err := tx.Exec(ctx, indexes); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, check, table, embeddingIndex, documentIndex, collectionIndex).Scan(&prepared); err != nil {
		return err
	}
	if !prepared {
		return fmt.Errorf("vector indexes do not match the required schema")
	}
	return nil
}

// TransactionalVectors marks vectors persisted by CompleteJob instead of PersistStage.
func (*VectorStore) TransactionalVectors() {}

func vectorLiteral(embedding []float32, dimensions int) (string, error) {
	if len(embedding) != dimensions {
		return "", fmt.Errorf("embedding dimension %d does not match configured dimension %d", len(embedding), dimensions)
	}
	var b strings.Builder
	b.WriteByte('[')
	nonzero := false
	for i, value := range embedding {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return "", fmt.Errorf("embedding contains a non-finite value")
		}
		nonzero = nonzero || value != 0
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(value), 'g', -1, 32))
	}
	if !nonzero {
		return "", fmt.Errorf("cosine embedding must be nonzero")
	}
	b.WriteByte(']')
	return b.String(), nil
}

func insertVectors(ctx context.Context, tx pgx.Tx, table string, chunks []domain.Chunk, dimensions int) error {
	literals := make([]string, len(chunks))
	layouts := make([]pgLayoutProvenance, len(chunks))
	for i, ch := range chunks {
		literal, err := vectorLiteral(ch.Embedding, dimensions)
		if err != nil {
			return err
		}
		layout, err := layoutProvenanceToSQL(ch.Metadata)
		if err != nil {
			return err
		}
		literals[i] = literal
		layouts[i] = layout
	}
	batch := &pgx.Batch{}
	for i, ch := range chunks {
		docType, _ := ch.Metadata["doc_type"].(string)
		if docType == "" {
			docType = domain.DefaultDocType
		}
		collection, _ := ch.Metadata["collection"].(string)
		kind, _ := ch.Metadata["kind"].(string)
		quality, _ := ch.Metadata["quality"].(string)
		batch.Queue(`INSERT INTO `+pgx.Identifier{table}.Sanitize()+`(chunk_id,document_id,chunk_index,doc_type,collection,text,kind,quality,token_count,embedding,pages,table_ids,row_ids)
   VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,''),$9,$10::text::vector,$11,$12,$13)
   ON CONFLICT(chunk_id) DO UPDATE SET document_id=EXCLUDED.document_id,chunk_index=EXCLUDED.chunk_index,doc_type=EXCLUDED.doc_type,collection=EXCLUDED.collection,text=EXCLUDED.text,kind=EXCLUDED.kind,quality=EXCLUDED.quality,token_count=EXCLUDED.token_count,embedding=EXCLUDED.embedding,pages=EXCLUDED.pages,table_ids=EXCLUDED.table_ids,row_ids=EXCLUDED.row_ids`,
			string(ch.ID), string(ch.DocumentID), ch.Index, docType, collection, ch.Text, kind, quality, ch.TokenCount, literals[i], layouts[i].pages, layouts[i].tableIDs, layouts[i].rowIDs)
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("insert vectors: %w", err)
	}
	return nil
}

// Upsert atomically inserts or replaces vectors in the default namespace. It holds the documents of the chunks until the
// vectors are committed, and returns ErrVectorDocumentGone when one of them was removed or its ID used again.
func (s *VectorStore) Upsert(ctx context.Context, namespace string, chunks []domain.Chunk) error {
	if namespace != "" {
		return fmt.Errorf("postgres: vector writes require the default namespace")
	}
	tx, err := s.client.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if err = holdVectorDocuments(ctx, tx, chunks); err != nil {
		return fmt.Errorf("postgres: upsert vectors: %w", err)
	}
	if err = insertVectors(ctx, tx, s.table, chunks, s.dimensions); err != nil {
		return fmt.Errorf("postgres: upsert vectors: %w", err)
	}
	if s.words != nil {
		if err = s.words.insert(ctx, tx, chunks); err != nil {
			return fmt.Errorf("postgres: upsert vectors: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// Query searches the default namespace or scopes a legacy namespace to its document.
func (s *VectorStore) Query(ctx context.Context, namespace string, embedding []float32, topK int, docType string) ([]domain.ScoredChunk, error) {
	filter := domain.VectorFilter{DocType: docType}
	if namespace != "" {
		filter.DocumentIDs = []string{namespace}
	}
	return s.QueryFiltered(ctx, embedding, topK, filter)
}

// QueryAllNamespaces searches the canonical default namespace.
func (s *VectorStore) QueryAllNamespaces(ctx context.Context, embedding []float32, topK int, docType string) ([]domain.ScoredChunk, error) {
	return s.QueryFiltered(ctx, embedding, topK, domain.VectorFilter{DocType: docType})
}

// ObservesVectorIncarnation reports that search reads incarnation with score.
func (*VectorStore) ObservesVectorIncarnation() bool { return true }

// QueryFiltered applies collection, type and ID constraints before ranking completed documents.
func (s *VectorStore) QueryFiltered(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	chunks, _, err := s.QueryFilteredDetailed(ctx, embedding, topK, filter)
	return chunks, err
}

// QueryFilteredWithExactness also reports whether exact ranking selected the results.
func (s *VectorStore) QueryFilteredWithExactness(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	chunks, report, err := s.QueryFilteredDetailed(ctx, embedding, topK, filter)
	return chunks, err == nil && report.Strategy == SearchStrategyExact, err
}

// QueryFilteredDetailed executes a scoped pgvector query and reports the selected
// search strategy and completion status. Calls rejected during input validation
// return SearchStatusError with an empty Strategy without touching PostgreSQL;
// impossible filters short-circuit with SearchStatusOK, an empty Strategy, and
// Probed=false. With grants and without exact search, the single statement inherits
// the pool isolation level, whereas probed paths use RepeatableRead for a
// consistent candidate count and ranking snapshot. A search without grants is
// always probed.
func (s *VectorStore) QueryFilteredDetailed(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, SearchReport, error) {
	if topK > 10000 {
		return nil, SearchReport{Status: SearchStatusError}, fmt.Errorf("postgres: topK must not exceed 10000")
	}
	if filter.MatchesNothing() {
		return []domain.ScoredChunk{}, SearchReport{Status: SearchStatusOK}, nil
	}
	literal, err := vectorLiteral(embedding, s.dimensions)
	if err != nil {
		return nil, SearchReport{Status: SearchStatusError}, err
	}
	// With grants, only the search itself shows how many chunks the principal reads.
	// A search with metadata conditions takes its place in searchListed.
	if filter.Authorized != nil && len(filter.Metadata) == 0 {
		if err = s.client.broadSearches.take(ctx); err != nil {
			return finishVectorSearch(ctx, SearchReport{Strategy: SearchStrategyProbe, Status: SearchStatusOK}, nil, err)
		}
		defer s.client.broadSearches.giveBack()
	}
	if _, _, err = appendMetadataPredicates(nil, filter.Metadata); err != nil {
		return nil, SearchReport{Status: SearchStatusError}, err
	}
	if filter.Authorized == nil || len(filter.Metadata) != 0 {
		return s.searchListed(ctx, literal, topK, filter)
	}
	// When probing, all ranking paths must use the probe's label eligibility.
	useProbe := s.exactScopeMax > 0
	searchQuery, searchArgs, ok := searchSQL(s.table, literal, topK, filter, useProbe)
	if !ok {
		return []domain.ScoredChunk{}, SearchReport{Status: SearchStatusOK}, nil
	}

	begin := beginSearchSQL
	report := SearchReport{Strategy: SearchStrategyHNSW, Status: SearchStatusOK}
	if useProbe {
		begin = beginProbedSearchSQL
		report.Strategy = SearchStrategyProbe
	}

	tx, err := s.client.Pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: begin})
	if err != nil {
		return finishVectorSearch(ctx, report, nil, err)
	}
	defer rollbackFencedWriterTx(ctx, tx)

	if useProbe {
		report.ProbeAttempted = true
		candidates, countErr := s.countCandidates(ctx, tx, filter)
		if countErr != nil {
			return finishVectorSearch(ctx, report, nil, countErr)
		}
		report.Probed = true
		report.Candidates = candidates
		if candidates <= s.exactScopeMax {
			report.Strategy = SearchStrategyExact
			if candidates == 0 {
				return finishVectorSearch(ctx, report, []domain.ScoredChunk{}, nil)
			}
			exactQuery, exactArgs, _ := exactSQL(s.table, literal, topK, s.exactScopeMax+1, filter)
			out, exactErr := scanScoredChunks(ctx, tx, exactQuery, exactArgs...)
			return finishVectorSearch(ctx, report, out, exactErr)
		}
	}

	out, report, err := rankByIndex(ctx, tx, topK, filter, report, searchQuery, searchArgs)
	return finishVectorSearch(ctx, report, out, err)
}

// indexSettings returns the settings for a search through the vector index. With
// grants PostgreSQL has to choose the plan: the index finds few of the chunks of a
// principal who may read little. For more than indexCandidates chunks it has to
// choose too, because the index cannot return a whole store.
func indexSettings(topK int, filter domain.VectorFilter) string {
	if filter.Authorized == nil && topK > 0 && topK <= indexCandidates {
		return wideIndexSQL
	}
	return indexOrderSQL
}

// rankByIndex runs a statement of searchSQL. PostgreSQL can answer it through the
// vector index, which can miss hits.
func rankByIndex(ctx context.Context, tx pgx.Tx, topK int, filter domain.VectorFilter, report SearchReport, query string, args []any) ([]domain.ScoredChunk, SearchReport, error) {
	report.Strategy = SearchStrategyHNSW
	if _, err := tx.Exec(ctx, indexSettings(topK, filter)); err != nil {
		return nil, report, err
	}
	out, err := scanScoredChunks(ctx, tx, query, args...)
	if err == nil && topK > 0 && len(out) < topK {
		report.Status = SearchStatusPartial
	}
	return out, report, err
}

// checksIndex reports whether rankStore can tell that the vector index missed chunks.
// The index cannot return a whole store, so PostgreSQL plans a search for more hits.
func checksIndex(topK int) bool { return topK > 0 && topK <= indexCandidates }

// rankStore searches the whole store, or the part of a label that covers it, through
// the vector index. With missed, the index left out a group of chunks, and the caller
// has to compare every one. entered tells that enterIndexSQL has run already.
func (s *VectorStore) rankStore(ctx context.Context, tx pgx.Tx, literal string, topK int, filter domain.VectorFilter, report SearchReport, entered bool) (out []domain.ScoredChunk, _ SearchReport, missed bool, err error) {
	report.Probed = true
	report.Strategy = SearchStrategyHNSW
	if checksIndex(topK) {
		if !entered {
			if _, err = tx.Exec(ctx, enterIndexSQL); err != nil {
				return nil, report, false, err
			}
		}
		query, args := storeSQL(s.table, literal, topK, filter)
		out, err = scanCheckedChunks(ctx, tx, &missed, query, args...)
		if err == nil && missed {
			_, err = tx.Exec(ctx, leaveIndexSQL)
			return nil, report, true, err
		}
		if err != nil || len(out) == topK {
			return out, report, false, err
		}
		// Many of the nearest chunks belong to documents that are not completed.
	}
	query, args, _ := searchSQL(s.table, literal, topK, filter, false)
	out, report, err = rankByIndex(ctx, tx, topK, filter, report, query, args)
	return out, report, false, err
}

// errBroadSearchWaits reports a search of more than listedExactScopeMax chunks
// that found no free place in the connection share of such searches.
var errBroadSearchWaits = errors.New("postgres: broad search has to wait")

// searchListed ranks the chunks of the documents that filter lists or selects by
// their collection, type or metadata, or all chunks. Only the count shows that a
// search without metadata conditions is broad. One that has to wait for its turn
// gives its connection back first and then counts again. A search by metadata
// always waits for its turn before it counts.
func (s *VectorStore) searchListed(ctx context.Context, literal string, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, SearchReport, error) {
	// No index covers the metadata, so even counting can read every document.
	var out []domain.ScoredChunk
	report, err := SearchReport{Strategy: SearchStrategyProbe, Status: SearchStatusOK}, errBroadSearchWaits
	if len(filter.Metadata) == 0 {
		out, report, err = s.rankListed(ctx, literal, topK, filter, false)
	}
	if errors.Is(err, errBroadSearchWaits) {
		if err = s.client.broadSearches.take(ctx); err != nil {
			return finishVectorSearch(ctx, report, nil, err)
		}
		defer s.client.broadSearches.giveBack()
		out, report, err = s.rankListed(ctx, literal, topK, filter, true)
	}
	if err == nil && report.Strategy == "" {
		return out, report, nil // The filter can match nothing, so no search ran.
	}
	return finishVectorSearch(ctx, report, out, err)
}

// rankListed is one attempt of searchListed. The number of matching chunks, and for
// a label also the number outside it, decides how they are ranked, never an
// estimate, so the same question is searched the same way on every call. A long
// list is counted too, because few of its documents may be stored. A caller that
// has a place in broadSearches sets hasPlace. Without it, a broad search that finds
// no free place returns errBroadSearchWaits. A search without any filter needs a
// place only after the vector index has missed chunks, so with one it skips the index.
func (s *VectorStore) rankListed(ctx context.Context, literal string, topK int, filter domain.VectorFilter, hasPlace bool) ([]domain.ScoredChunk, SearchReport, error) {
	ownPlace, unfiltered := false, !filtersWithoutGrants(filter) && len(filter.Metadata) == 0
	countSQL := listedCountSQL
	if len(filter.Metadata) != 0 {
		countSQL = probeSQL // Only documents has the metadata.
	}
	countQuery, countArgs, ok := countSQL(s.table, listedExactScopeMax+1, filter)
	if !ok {
		return []domain.ScoredChunk{}, SearchReport{Status: SearchStatusOK}, nil
	}
	report := SearchReport{Strategy: SearchStrategyProbe, Status: SearchStatusOK}
	defer func() { // Runs after the rollback, when the connection is free.
		if ownPlace {
			s.client.broadSearches.giveBack()
		}
	}()
	takePlace := func() bool {
		if !hasPlace && !ownPlace {
			ownPlace = s.client.broadSearches.tryTake()
		}
		return hasPlace || ownPlace
	}
	begin, entered := beginListedSearchSQL, unfiltered && !hasPlace && checksIndex(topK)
	if entered {
		begin = beginStoreSearchSQL
	}
	tx, err := s.client.Pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: begin})
	if err != nil {
		return nil, report, err
	}
	defer rollbackFencedWriterTx(ctx, tx)

	report.ProbeAttempted = true
	err = tx.QueryRow(ctx, countQuery, withUUIDs(countArgs)...).Scan(&report.Candidates)
	if err != nil {
		return nil, report, err
	}
	if entered && report.Candidates <= listedExactScopeMax {
		if _, err = tx.Exec(ctx, leaveIndexSQL); err != nil {
			return nil, report, err
		}
	}
	if report.Candidates > listedExactScopeMax {
		covers := unfiltered && !hasPlace
		if !unfiltered {
			if !takePlace() {
				return nil, report, errBroadSearchWaits
			}
			// These counts can read every chunk too.
			if covers, err = s.labelCoversStore(ctx, tx, filter, report.Candidates); err != nil {
				return nil, report, err
			}
		}
		if covers {
			out, indexReport, missed, indexErr := s.rankStore(ctx, tx, literal, topK, filter, report, entered)
			if indexErr != nil || !missed {
				return out, indexReport, indexErr
			}
			if !takePlace() {
				return nil, report, errBroadSearchWaits
			}
		}
		// Counting on can take as long as the search, because it reads the metadata
		// of every document. A store within the exact limit does not need it.
		var stored int
		err = tx.QueryRow(ctx, storedCountSQL(s.table), listedRankedScopeMax+1).Scan(&stored)
		if err != nil {
			return nil, report, err
		}
		if stored > listedRankedScopeMax {
			countQuery, countArgs, _ = countSQL(s.table, listedRankedScopeMax+1, filter)
			err = tx.QueryRow(ctx, countQuery, withUUIDs(countArgs)...).Scan(&report.Candidates)
			if err != nil {
				return nil, report, err
			}
		}
	}
	report.Probed = true
	report.Strategy = SearchStrategyExact
	var settings, query string
	var args []any
	switch {
	case report.Candidates == 0:
		return []domain.ScoredChunk{}, report, nil
	case report.Candidates <= listedExactScopeMax:
		query, args, _ = exactSQL(s.table, literal, topK, listedExactScopeMax+1, filter)
	case report.Candidates <= listedRankedScopeMax:
		settings = rankedSettingsSQL
		query, args, _ = rankedSQL(s.table, literal, topK, filter)
	default:
		report.Strategy = SearchStrategyHNSW
		settings = nearestSettingsSQL
		query, args = nearestSQL(s.table, literal, topK, filter)
	}
	if settings != "" {
		if _, err = tx.Exec(ctx, settings); err != nil {
			return nil, report, err
		}
	}
	out, err := scanScoredChunks(ctx, tx, query, withUUIDs(args)...)
	if err == nil && report.Strategy == SearchStrategyHNSW && topK > 0 && len(out) < topK {
		report.Status = SearchStatusPartial
	}
	return out, report, err
}

// labelCoversStore reports whether filter names only labels that cover the store.
// matching is the number of matching chunks counted so far; there can be more.
func (s *VectorStore) labelCoversStore(ctx context.Context, tx pgx.Tx, filter domain.VectorFilter, matching int) (bool, error) {
	if filter.DocumentIDs != nil || len(filter.Metadata) != 0 {
		return false, nil
	}
	var outside int
	query, args := outsideCountSQL(s.table, coveredOutsideMax+1, filter)
	if err := tx.QueryRow(ctx, query, args...).Scan(&outside); err != nil {
		return false, err
	}
	needed := coveringPart * outside
	if outside > coveredOutsideMax || needed <= matching {
		return outside <= coveredOutsideMax, nil
	}
	// The label columns are never null, so all other chunks match. Counting all of
	// them can use any index, while none covers the type alone.
	var stored int
	needed += outside
	err := tx.QueryRow(ctx, storedCountSQL(s.table), needed).Scan(&stored)
	return stored >= needed, err
}

// withUUIDs replaces the lists of canonical IDs in args by UUID values. The driver
// takes much longer for the text of a long list, and it is sent twice.
func withUUIDs(args []any) []any {
	for i, arg := range args {
		if ids, ok := arg.([]string); ok {
			values := make([]pgtype.UUID, len(ids))
			for j, id := range ids {
				parsed, err := uuid.Parse(id)
				values[j] = pgtype.UUID{Bytes: parsed, Valid: err == nil}
			}
			args[i] = values
		}
	}
	return args
}

// countCandidates counts the filter's candidates in tx, up to one more than the
// exact scope limit. A count of readable documents runs in a savepoint whose
// rollback restores the planner settings before ranking. After an error the
// caller must roll back tx, which restores them as well.
func (s *VectorStore) countCandidates(ctx context.Context, tx pgx.Tx, filter domain.VectorFilter) (candidates int, err error) {
	query, args, ok := probeSQL(s.table, s.exactScopeMax+1, filter)
	if !ok {
		return 0, nil
	}
	if !countsReadableDocuments(filter) {
		err = tx.QueryRow(ctx, query, args...).Scan(&candidates)
		return candidates, err
	}
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return 0, err
	}
	err = stopEarly(ctx, savepoint, false)
	if err != nil {
		return 0, err
	}
	err = savepoint.QueryRow(ctx, query, args...).Scan(&candidates)
	if err != nil {
		return 0, err
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	err = savepoint.Rollback(rollbackCtx)
	if err != nil {
		return 0, fmt.Errorf("restore planner settings: %w", err)
	}
	return candidates, nil
}

func scanScoredChunks(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]domain.ScoredChunk, error) {
	return scanCheckedChunks(ctx, tx, nil, query, args...)
}

// scanCheckedChunks is scanScoredChunks for a statement with one more column, which
// goes to missed and is the same in every row.
func scanCheckedChunks(ctx context.Context, tx pgx.Tx, missed *bool, query string, args ...any) ([]domain.ScoredChunk, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ScoredChunk, 0)
	for rows.Next() {
		var sc domain.ScoredChunk
		var docType, collection string
		var kind, quality, revision, attempt *string
		var incarnationRequired bool
		var rawPages pgtype.Array[pgtype.Int4]
		var rawTableIDs, rawRowIDs pgtype.Array[pgtype.Text]
		columns := []any{&sc.Chunk.ID, &sc.Chunk.DocumentID, &sc.Chunk.Index, &docType, &collection, &sc.Chunk.Text, &kind, &quality, &sc.Chunk.TokenCount, &rawPages, &rawTableIDs, &rawRowIDs, &sc.Score, &sc.ObservedIncarnation, &revision, &attempt, &incarnationRequired, &sc.SearchSnapshot}
		if missed != nil {
			columns = append(columns, missed)
		}
		if scanErr := rows.Scan(columns...); scanErr != nil {
			return nil, scanErr
		}
		sc.Chunk.Metadata = map[string]any{"doc_type": docType}
		if collection != "" {
			sc.Chunk.Metadata["collection"] = collection
		}
		if kind != nil {
			sc.Chunk.Metadata["kind"] = *kind
		}
		if quality != nil {
			sc.Chunk.Metadata["quality"] = *quality
		}
		published := revision != nil && attempt != nil
		if published {
			sc.Chunk.Metadata[domain.VectorRevisionKey] = *revision
			sc.Chunk.Metadata[domain.VectorAttemptKey] = *attempt
		}
		if published || incarnationRequired {
			sc.Chunk.VectorIncarnation = sc.ObservedIncarnation
		}
		if layoutErr := applyLayoutProvenanceFromSQL(sc.Chunk.Metadata, rawPages, rawTableIDs, rawRowIDs); layoutErr != nil {
			return nil, layoutErr
		}
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// filtersWithoutGrants reports whether filter names a collection, a type or
// documents, and nothing else decides what its caller may read.
func filtersWithoutGrants(filter domain.VectorFilter) bool {
	return filter.Authorized == nil && (filter.DocType != "" || filter.Collection != "" || filter.DocumentIDs != nil)
}

// GrantScope reports that search joins the readable-document relation itself.
func (*VectorStore) GrantScope() domain.GrantScopeKind { return domain.GrantScopeRelation }

// SupportsDocumentSets reports that search also joins a set's membership, so a
// query that carries a set is confined to it inside the ranking statement.
func (*VectorStore) SupportsDocumentSets() bool { return true }

// SupportsMetadataFilter reports that the count and the ranking statement both
// apply the metadata conditions of a filter.
func (*VectorStore) SupportsMetadataFilter() bool { return true }

var (
	_ domain.DocumentSetScopedVectorStore = (*VectorStore)(nil)
	_ domain.MetadataFilteredVectorStore  = (*VectorStore)(nil)
)

// authorizedJoin restricts the completed documents joined as d to those the
// filter's subject may read at their current incarnation. The relation sits in
// the FROM clause, so ranking and LIMIT only ever see readable rows. A scope
// that does not name both a tenant and a principal matches nothing. A scope
// bound to a document set joins the set's readable members instead, which are
// the same rows further limited to the set's immutable membership. documents is
// the position of the uuid[] argument that lists the documents to search, or
// zero for all of them. Nothing else in the statement applies that list; see
// appendFilterPredicates.
func authorizedJoin(args []any, scope *domain.AuthorizedScope, documents int) (join string, next []any, matches bool) {
	if scope == nil {
		return "", args, true
	}
	args, ok := appendReader(args, scope)
	if !ok {
		return "", nil, false
	}
	if scope.DocumentSet == nil {
		return fmt.Sprintf(` JOIN grant_catalog_readable_documents g ON g.tenant_id=$%d::uuid AND g.principal_id=$%d::uuid
  AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id)`, len(args)-1, len(args)) + candidateRestriction(documents), args, true
	}
	set, setErr := uuid.Parse(scope.DocumentSet.ID)
	if setErr != nil {
		return "", nil, false
	}
	args = append(args, set.String())
	return fmt.Sprintf(` JOIN grant_catalog_document_set_readable g ON g.tenant_id=$%d::uuid AND g.principal_id=$%d::uuid
  AND g.set_id=$%d::uuid AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id)`, len(args)-2, len(args)-1, len(args)) + candidateRestriction(documents), args, true
}

// appendReader appends the tenant and the principal of scope, unless one of them
// is missing or malformed.
func appendReader(args []any, scope *domain.AuthorizedScope) (next []any, ok bool) {
	tenant, tenantErr := uuid.Parse(scope.TenantID)
	principal, principalErr := uuid.Parse(scope.PrincipalID)
	if tenantErr != nil || principalErr != nil {
		return nil, false
	}
	return append(args, tenant.String(), principal.String()), true
}

// appendLabelPredicates matches the filter's labels on the chunk and, unless
// documents is empty, on the relation with that alias too.
func appendLabelPredicates(args []any, filter domain.VectorFilter, documents string) (predicates string, next []any) {
	var b strings.Builder
	for _, label := range []struct{ column, value string }{
		{"doc_type", filter.DocType},
		{"collection", filter.Collection},
	} {
		if label.value != "" {
			args = append(args, label.value)
			fmt.Fprintf(&b, " AND v.%s=$%d", label.column, len(args))
			if documents != "" {
				fmt.Fprintf(&b, " AND %s.%s=$%d", documents, label.column, len(args))
			}
		}
	}
	return b.String(), args
}

// canonicalListedIDs keeps the IDs of an allowlist that are canonical UUIDs.
func canonicalListedIDs(listed []string) []string {
	ids := make([]string, 0, len(listed))
	for _, id := range listed {
		if parsed, err := uuid.Parse(id); err == nil && parsed.String() == id {
			ids = append(ids, id)
		}
	}
	return ids
}

// appendFilterPredicates also reports the position of the document allowlist
// argument, or zero without one. With grants the caller must pass it on to
// authorizedJoin, because the predicates then do not hold the list. Metadata
// conditions need the relation documents as d.
func appendFilterPredicates(args []any, filter domain.VectorFilter, matchDocumentLabels bool) (predicates string, nextArgs []any, documents int, matches bool) {
	labeled := ""
	if matchDocumentLabels {
		labeled = "d"
	}
	predicates, args = appendLabelPredicates(args, filter, labeled)
	if filter.DocumentIDs != nil {
		ids := canonicalListedIDs(filter.DocumentIDs)
		if len(ids) == 0 {
			return "", nil, 0, false
		}
		args = append(args, ids)
		documents = len(args)
		// With grants, authorizedJoin applies the list to the readable documents,
		// and every chunk joins one of them. If the list stood here as well, the
		// server would read all of it again for each readable document.
		if filter.Authorized == nil {
			predicates += fmt.Sprintf(" AND v.document_id=ANY($%d::uuid[])", documents)
		}
	}
	conditions, args, err := appendMetadataPredicates(args, filter.Metadata)
	if err != nil {
		return "", nil, 0, false
	}
	return predicates + conditions, args, documents, true
}

// countsReadableDocuments reports whether filter selects everything its subject
// may read, optionally by label. Only then may the count be planned to stop
// early: a document set or a document list already bounds what is read, and
// metadata conditions need the relation documents.
func countsReadableDocuments(filter domain.VectorFilter) bool {
	return filter.Authorized != nil && filter.Authorized.DocumentSet == nil && filter.DocumentIDs == nil && len(filter.Metadata) == 0
}

// probeSQL counts the filter's candidates up to limit.
func probeSQL(table string, limit int, filter domain.VectorFilter) (query string, args []any, matches bool) {
	if countsReadableDocuments(filter) {
		return readableProbeSQL(table, limit, filter)
	}
	predicates, args, documents, ok := appendFilterPredicates(nil, filter, true)
	if !ok {
		return "", nil, false
	}
	join, args, ok := authorizedJoin(args, filter.Authorized, documents)
	if !ok {
		return "", nil, false
	}
	args = append(args, limit)
	query = fmt.Sprintf(`SELECT count(*) FROM (
 SELECT 1
 FROM %s v JOIN documents d ON d.id=v.document_id AND d.status='completed'%s
 WHERE TRUE%s
 LIMIT $%d
) s`, pgx.Identifier{table}.Sanitize(), join, predicates, len(args))
	return query, args, true
}

// listedCountSQL counts the chunks with the labels and documents of filter up to
// limit. It does not join documents, which would take as long as the exact search.
// It can thus count a chunk that ranking leaves out, but never misses one.
func listedCountSQL(table string, limit int, filter domain.VectorFilter) (query string, args []any, matches bool) {
	predicates, args, _, ok := appendFilterPredicates(nil, filter, false)
	if !ok {
		return "", nil, false
	}
	args = append(args, limit)
	return fmt.Sprintf(`SELECT count(*) FROM (
 SELECT 1
 FROM %s v
 WHERE TRUE%s
 LIMIT $%d
) s`, pgx.Identifier{table}.Sanitize(), predicates, len(args)), args, true
}

// outsideCountSQL counts the chunks without the labels of filter up to limit.
func outsideCountSQL(table string, limit int, filter domain.VectorFilter) (query string, args []any) {
	labels, args := appendLabelPredicates(nil, filter, "")
	args = append(args, limit)
	return fmt.Sprintf(`SELECT count(*) FROM (
 SELECT 1
 FROM %s v
 WHERE NOT (TRUE%s)
 LIMIT $%d
) s`, pgx.Identifier{table}.Sanitize(), labels, len(args)), args
}

// storedCountSQL counts the chunks of the whole store up to its argument.
func storedCountSQL(table string) string {
	return `SELECT count(*) FROM (SELECT 1 FROM ` + pgx.Identifier{table}.Sanitize() + ` LIMIT $1) s`
}

// readableProbeSQL is probeSQL for a filter that countsReadableDocuments. The
// readable relation holds only completed documents at their current incarnation,
// so it does not join documents a second time.
func readableProbeSQL(table string, limit int, filter domain.VectorFilter) (query string, args []any, matches bool) {
	predicates, args := appendLabelPredicates(nil, filter, "g")
	args, ok := appendReader(args, filter.Authorized)
	if !ok {
		return "", nil, false
	}
	args = append(args, limit)
	query = fmt.Sprintf(`SELECT count(*) FROM (
 SELECT 1
 FROM %s v JOIN grant_catalog_readable_documents g ON g.tenant_id=$%d::uuid AND g.principal_id=$%d::uuid
  AND g.document_id=v.document_id
 WHERE TRUE%s
 LIMIT $%d
) s`, pgx.Identifier{table}.Sanitize(), len(args)-2, len(args)-1, predicates, len(args))
	return query, args, true
}

// Capture publication identity from the same document snapshot used to rank the row.
const rankedIdentitySQL = `COALESCE(d.incarnation,d.id)::text AS observed_incarnation,
 CASE WHEN d.scoped_vectors AND d.vector_attempt IS NOT NULL AND NOT d.vector_mutation_pending
      THEN COALESCE(d.incarnation,d.id)::text END AS observed_revision,
 CASE WHEN d.scoped_vectors AND d.vector_attempt IS NOT NULL AND NOT d.vector_mutation_pending
      THEN d.vector_attempt::text END AS observed_attempt,
 d.vector_incarnation_required`

// searchSnapshotSQL tells which transactions the search saw. The check of its hits
// can lose them, and only this tells whether their document changed in between.
const searchSnapshotSQL = `(SELECT pg_current_snapshot()::text)`

func exactSQL(table, literal string, topK, scopeLimit int, filter domain.VectorFilter) (query string, args []any, matches bool) {
	predicates, args, documents, ok := appendFilterPredicates([]any{literal}, filter, true)
	if !ok {
		return "", nil, false
	}
	join, args, ok := authorizedJoin(args, filter.Authorized, documents)
	if !ok {
		return "", nil, false
	}
	args = append(args, scopeLimit)
	scopeArg := len(args)
	limitClause := ""
	if topK > 0 {
		args = append(args, topK)
		limitClause = fmt.Sprintf(" LIMIT $%d", len(args))
	}
	query = fmt.Sprintf(`WITH candidates AS MATERIALIZED (
 SELECT v.chunk_id,v.embedding <=> $1::text::vector AS distance,
        `+rankedIdentitySQL+`
 FROM %[1]s v JOIN documents d ON d.id=v.document_id AND d.status='completed'%[5]s
 WHERE TRUE%[2]s
 LIMIT $%[3]d
),
ranked AS (
 SELECT chunk_id,distance,observed_incarnation,observed_revision,observed_attempt,vector_incarnation_required
 FROM candidates
 ORDER BY distance,chunk_id%[4]s
)
SELECT v.chunk_id,v.document_id::text,v.chunk_index,v.doc_type,v.collection,v.text,v.kind,v.quality,v.token_count,v.pages,v.table_ids,v.row_ids,1-r.distance,
       r.observed_incarnation,r.observed_revision,r.observed_attempt,r.vector_incarnation_required,`+searchSnapshotSQL+`
FROM ranked r JOIN %[1]s v ON v.chunk_id=r.chunk_id
ORDER BY r.distance,v.chunk_id`, pgx.Identifier{table}.Sanitize(), predicates, scopeArg, limitClause, join)
	return query, args, true
}

// rankedSQL finds the same hits as exactSQL without keeping a list of all
// candidates, and it reads the columns of the hits only. The vector index orders
// by the plain distance, so adding zero keeps it out of every plan.
func rankedSQL(table, literal string, topK int, filter domain.VectorFilter) (query string, args []any, matches bool) {
	predicates, args, documents, ok := appendFilterPredicates([]any{literal}, filter, true)
	if !ok {
		return "", nil, false
	}
	join, args, ok := authorizedJoin(args, filter.Authorized, documents)
	if !ok {
		return "", nil, false
	}
	// PostgreSQL takes a distance for cheap. Without a value of the document in it,
	// it would compute the distances of the whole store before it reads metadata.
	zero := "0"
	if len(filter.Metadata) != 0 {
		zero = "0*length(d.status)"
	}
	limitClause := ""
	if topK > 0 {
		args = append(args, topK)
		limitClause = fmt.Sprintf(" LIMIT $%d", len(args))
	}
	query = fmt.Sprintf(`WITH ranked AS MATERIALIZED (
 SELECT v.chunk_id,(v.embedding <=> $1::text::vector)+%[5]s AS distance
 FROM %[1]s v JOIN documents d ON d.id=v.document_id AND d.status='completed'%[2]s
 WHERE TRUE%[3]s
 ORDER BY distance,v.chunk_id%[4]s
)
SELECT v.chunk_id,v.document_id::text,v.chunk_index,v.doc_type,v.collection,v.text,v.kind,v.quality,v.token_count,v.pages,v.table_ids,v.row_ids,1-r.distance,
       `+rankedIdentitySQL+`,`+searchSnapshotSQL+`
FROM ranked r JOIN %[1]s v ON v.chunk_id=r.chunk_id JOIN documents d ON d.id=v.document_id
ORDER BY r.distance,v.chunk_id`, pgx.Identifier{table}.Sanitize(), join, predicates, limitClause, zero)
	return query, args, true
}

func searchSQL(table, literal string, topK int, filter domain.VectorFilter, matchDocumentLabels bool) (query string, args []any, matches bool) {
	query, args, matches = matchingSQL(table, literal, topK, filter, matchDocumentLabels)
	if !matches {
		return "", nil, false
	}
	return query + " ORDER BY distance,chunk_id", args, true
}

// storeSQL reads the nearest chunks from the vector index and compares the question
// with a sample of the store. The last column tells whether the sample has a chunk
// that the index should have found. A chunk ID is a hash, so the first ones are a
// random sample. It is the same for every question and thus stays in memory. Whoever
// sets a lower number of candidates in the database wants less work for each search,
// so there is no sample then.
func storeSQL(table, literal string, topK int, filter domain.VectorFilter) (query string, args []any) {
	predicates, args, _, _ := appendFilterPredicates([]any{literal}, filter, false)
	args = append(args, missedRank, topK, missedSample, missedLeast)
	return fmt.Sprintf(`WITH near AS MATERIALIZED (
 SELECT v.chunk_id,v.document_id,v.embedding <=> $1::text::vector AS distance
 FROM %[1]s v
 WHERE TRUE%[2]s
 ORDER BY distance LIMIT greatest($%[4]d,least($%[3]d,current_setting('hnsw.ef_search')::int))
), hits AS MATERIALIZED (
 SELECT n.chunk_id,n.distance,
        `+rankedIdentitySQL+`
 FROM (SELECT * FROM near ORDER BY distance,chunk_id) n JOIN documents d ON d.id=n.document_id AND d.status='completed'
 ORDER BY n.distance,n.chunk_id LIMIT $%[4]d
), sample AS MATERIALIZED (
 SELECT chunk_id,(embedding <=> $1::text::vector)+0 AS distance
 FROM (SELECT chunk_id,embedding FROM %[1]s ORDER BY chunk_id LIMIT $%[5]d) s
), missed AS (
 SELECT 1
 FROM sample s JOIN %[1]s v ON v.chunk_id=s.chunk_id JOIN documents d ON d.id=v.document_id AND d.status='completed'
 WHERE s.distance<(SELECT max(distance) FROM near) AND NOT EXISTS (SELECT 1 FROM near n WHERE n.chunk_id=s.chunk_id)%[2]s
)
SELECT v.chunk_id,v.document_id::text,v.chunk_index,v.doc_type,v.collection,v.text,v.kind,v.quality,v.token_count,v.pages,v.table_ids,v.row_ids,1-h.distance,
       h.observed_incarnation,h.observed_revision,h.observed_attempt,h.vector_incarnation_required,`+searchSnapshotSQL+`,
       CASE WHEN current_setting('hnsw.ef_search')::int<%[7]d THEN false ELSE (SELECT count(*) FROM missed)>=$%[6]d END
FROM hits h JOIN %[1]s v ON v.chunk_id=h.chunk_id
ORDER BY h.distance,v.chunk_id`, pgx.Identifier{table}.Sanitize(), predicates, len(args)-3, len(args)-2, len(args)-1, len(args), indexCandidates), args
}

// nearestSQL takes listedCandidates matching chunks from the vector index, which
// returns them only roughly in order, and ranks them again. PostgreSQL takes the
// order of the index for exact, so without adding zero it would read just the
// first topK. The filter must match documents.
func nearestSQL(table, literal string, topK int, filter domain.VectorFilter) (query string, args []any) {
	candidates := topK
	if topK > 0 {
		candidates = max(topK, listedCandidates)
	}
	query, args, _ = matchingSQL(table, literal, candidates, filter, true)
	query += " ORDER BY distance+0,chunk_id"
	if topK > 0 {
		args = append(args, topK)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	return query, args
}

// matchingSQL reads the limit nearest chunks that match filter, or all of them if
// limit is zero. The caller orders them.
func matchingSQL(table, literal string, limit int, filter domain.VectorFilter, matchDocumentLabels bool) (query string, args []any, matches bool) {
	predicates, args, documents, ok := appendFilterPredicates([]any{literal}, filter, matchDocumentLabels)
	if !ok {
		return "", nil, false
	}
	join, args, ok := authorizedJoin(args, filter.Authorized, documents)
	if !ok {
		return "", nil, false
	}
	query = `SELECT v.chunk_id,v.document_id::text,v.chunk_index,v.doc_type,v.collection,v.text,v.kind,v.quality,v.token_count,v.pages,v.table_ids,v.row_ids,v.embedding <=> $1::text::vector AS distance,
 ` + rankedIdentitySQL + `
 FROM ` + pgx.Identifier{table}.Sanitize() + ` v JOIN documents d ON d.id=v.document_id AND d.status='completed'` + join + ` WHERE TRUE` + predicates
	if limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(" ORDER BY distance LIMIT $%d", len(args))
	}
	return `SELECT chunk_id,document_id,chunk_index,doc_type,collection,text,kind,quality,token_count,pages,table_ids,row_ids,1-distance,
        observed_incarnation,observed_revision,observed_attempt,vector_incarnation_required,` + searchSnapshotSQL + `
 FROM (` + query + `) s`, args, true
}

func finishVectorSearch(ctx context.Context, report SearchReport, chunks []domain.ScoredChunk, err error) ([]domain.ScoredChunk, SearchReport, error) {
	if err != nil {
		report.Status, err = classifyAndWrapSearchError(ctx, err)
	}
	recordSearchTelemetry(ctx, report, len(chunks), err)
	return chunks, report, err
}

func classifyAndWrapSearchError(ctx context.Context, err error) (SearchStatus, error) {
	status, err := classifySearchError(ctx, err)
	return status, fmt.Errorf("postgres: query vectors: %w", err)
}

func classifySearchError(ctx context.Context, err error) (SearchStatus, error) {
	// Explicit caller cancellation or deadline takes precedence over server
	// SQLSTATE 57014, which covers statement timeouts and administrative cancellation.
	cause := ctx.Err()
	if cause == nil {
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, context.Canceled):
			cause = context.Canceled
		case errors.Is(err, context.DeadlineExceeded), errors.As(err, &pgErr) && pgErr.Code == "57014":
			cause = context.DeadlineExceeded
		}
	}
	status := SearchStatusError
	switch cause {
	case context.Canceled:
		status = SearchStatusCanceled
	case context.DeadlineExceeded:
		status = SearchStatusTimeout
	}
	if cause != nil && !errors.Is(err, cause) {
		err = fmt.Errorf("%w: %w", cause, err)
	}
	return status, err
}

func recordSearchTelemetry(ctx context.Context, report SearchReport, results int, err error) {
	metrics.FromContext(ctx).PGVectorSearch.WithLabelValues(string(report.Strategy), string(report.Status)).Inc()
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		attrs := []attribute.KeyValue{
			attribute.String("quarry.vector.strategy", string(report.Strategy)),
			attribute.String("quarry.vector.status", string(report.Status)),
		}
		if report.Probed {
			attrs = append(attrs, attribute.Int("quarry.vector.scope_candidates", report.Candidates))
		}
		span.SetAttributes(attrs...)
	}
	if err != nil {
		slog.DebugContext(ctx, "pgvector query failed", "strategy", report.Strategy, "status", report.Status, "error", tracing.ErrorForTelemetry(ctx, err))
		return
	}
	slog.DebugContext(ctx, "pgvector query completed", "strategy", report.Strategy, "status", report.Status, "results", results)
}

// DeleteByDocID removes all vectors belonging to a document.
func (s *VectorStore) DeleteByDocID(ctx context.Context, docID string) error {
	parsed, err := uuid.Parse(docID)
	if err != nil {
		return fmt.Errorf("postgres: invalid document ID: %w", err)
	}
	_, err = s.client.execRemoval(ctx, `DELETE FROM `+pgx.Identifier{s.table}.Sanitize()+` WHERE document_id=$1`, parsed.String())
	return err
}

// DeleteAllVectorsInNamespace removes a document scope or the entire default namespace.
func (s *VectorStore) DeleteAllVectorsInNamespace(ctx context.Context, namespace string) error {
	if namespace != "" {
		return s.DeleteByDocID(ctx, namespace)
	}
	_, err := s.client.Pool.Exec(ctx, `DELETE FROM `+pgx.Identifier{s.table}.Sanitize())
	return err
}

// Ping verifies that the vector table is available for search.
func (s *VectorStore) Ping(ctx context.Context) error {
	_, err := s.client.Pool.Exec(ctx, `SELECT 1 FROM `+pgx.Identifier{s.table}.Sanitize()+` LIMIT 0`)
	return err
}

// MaxFetchIDs bounds the keys of one Fetch or DeleteIDs call.
const MaxFetchIDs = 1000

func parseVectorText(text string) ([]float32, error) {
	text = strings.TrimSpace(text)
	if len(text) < 2 || text[0] != '[' || text[len(text)-1] != ']' {
		return nil, fmt.Errorf("unrecognized vector text")
	}
	parts := strings.Split(text[1:len(text)-1], ",")
	out := make([]float32, len(parts))
	for i, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 32)
		if err != nil {
			return nil, fmt.Errorf("unrecognized vector value: %w", err)
		}
		out[i] = float32(value)
	}
	return out, nil
}

// Fetch returns the stored vectors for the supplied keys. Missing keys are absent from the result.
func (s *VectorStore) Fetch(ctx context.Context, ids []string) (map[string]domain.Chunk, error) {
	out := make(map[string]domain.Chunk, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if len(ids) > MaxFetchIDs {
		return nil, fmt.Errorf("postgres: fetch accepts at most %d keys", MaxFetchIDs)
	}
	rows, err := s.client.Pool.Query(ctx, `SELECT chunk_id,document_id::text,chunk_index,doc_type,collection,text,kind,quality,token_count,pages,table_ids,row_ids,embedding::text
 FROM `+pgx.Identifier{s.table}.Sanitize()+` WHERE chunk_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("postgres: fetch vectors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var chunk domain.Chunk
		var id, docType, collection, embedding string
		var kind, quality *string
		var rawPages pgtype.Array[pgtype.Int4]
		var rawTableIDs, rawRowIDs pgtype.Array[pgtype.Text]
		if err = rows.Scan(&id, &chunk.DocumentID, &chunk.Index, &docType, &collection, &chunk.Text, &kind, &quality, &chunk.TokenCount, &rawPages, &rawTableIDs, &rawRowIDs, &embedding); err != nil {
			return nil, fmt.Errorf("postgres: read vector: %w", err)
		}
		chunk.ID = domain.ChunkID(id)
		if chunk.Embedding, err = parseVectorText(embedding); err != nil {
			return nil, fmt.Errorf("postgres: decode vector %s: %w", id, err)
		}
		chunk.Metadata = map[string]any{"doc_type": docType, "collection": collection}
		if kind != nil {
			chunk.Metadata["kind"] = *kind
		}
		if quality != nil {
			chunk.Metadata["quality"] = *quality
		}
		if layoutErr := applyLayoutProvenanceFromSQL(chunk.Metadata, rawPages, rawTableIDs, rawRowIDs); layoutErr != nil {
			return nil, layoutErr
		}
		out[id] = chunk
	}
	return out, rows.Err()
}

// ListIDs returns up to limit keys after the cursor in ascending order and the
// cursor for the next page, which is empty at the end.
func (s *VectorStore) ListIDs(ctx context.Context, after string, limit int) (ids []string, next string, err error) {
	if limit < 1 || limit > 10000 {
		return nil, "", errors.New("postgres: page size must be between 1 and 10000")
	}
	rows, err := s.client.Pool.Query(ctx, `SELECT chunk_id FROM `+pgx.Identifier{s.table}.Sanitize()+` WHERE chunk_id > $1 ORDER BY chunk_id LIMIT $2`, after, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("postgres: list vector keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, "", fmt.Errorf("postgres: read vector key: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(ids) > limit {
		ids = ids[:limit]
		next = ids[limit-1]
	}
	return ids, next, nil
}

// DeleteIDs removes vectors by key. Missing keys are ignored.
func (s *VectorStore) DeleteIDs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > MaxFetchIDs {
		return fmt.Errorf("postgres: delete accepts at most %d keys", MaxFetchIDs)
	}
	if _, err := s.client.Pool.Exec(ctx, `DELETE FROM `+pgx.Identifier{s.table}.Sanitize()+` WHERE chunk_id = ANY($1)`, ids); err != nil {
		return fmt.Errorf("postgres: delete vectors: %w", err)
	}
	return nil
}
