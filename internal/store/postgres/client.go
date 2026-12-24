// Package postgres provides chunk metadata and document fingerprint storage.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Client manages the PostgreSQL connection pool and provides
// chunk metadata and document fingerprint operations.
type Client struct {
	GenerationLedger
	Pool             *Pool
	vectorDimensions atomic.Int64
	vectorTable      atomic.Pointer[string]
	chunkWords       atomic.Pointer[ChunkWords]
	vectorPin        atomic.Pointer[vectorPin]
	vectorStateReady atomic.Bool
	authzMode        atomic.Pointer[string]
	writerSlots      chan struct{}
	legacy           legacySlots
	broadSearches    connectionShare
	admissions       connectionShare
	metadataChanges  connectionShare
	hostedManifests  atomic.Bool
	storedScans      atomic.Bool
	now              func() time.Time
	rules            func(extractor.FileType) extractor.Rules
	scopedHooks      *scopedDeletionHooks
	// metadataSchema is the bound metadata schema, or empty when metadata
	// objects resolve through the search path.
	metadataSchema string
}

func (c *Client) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// EnableHostedVectorManifests enables writing and sweeping hosted revisions.
// Tagged transactional deletion checks for external manifests independently of
// this setting and reads only their document, incarnation and state.
func (c *Client) EnableHostedVectorManifests(enabled bool) {
	c.hostedManifests.Store(enabled)
}

// laterConnectTimeout limits a connection that the pool opens after start-up.
// The handshake outlives the caller that asked for it and holds a pool slot.
const laterConnectTimeout = 10 * time.Second

// Option customizes PostgreSQL pool construction. An option that sets
// BeforeClose keeps it; it runs after the client closes the socket of a
// connection that pgx has already marked closed.
type Option func(*pgxpool.Config)

// WithQueryTracer installs a query tracer on every pooled connection.
func WithQueryTracer(tracer pgx.QueryTracer) Option {
	return func(config *pgxpool.Config) { config.ConnConfig.Tracer = tracer }
}

// NewClient creates a PostgreSQL client from DATABASE_URL. Startup stops
// waiting for configuration files when ctx ends. Metadata objects resolve
// through the login's search path.
func NewClient(ctx context.Context, databaseURL string, opts ...Option) (*Client, error) {
	return newClient(ctx, databaseURL, poolConfig, opts)
}

type preparedConfig struct {
	config *pgxpool.Config
	err    error
}

func newClient(ctx context.Context, databaseURL string, parse func(string) (*pgxpool.Config, error), opts []Option) (*Client, error) {
	return newBoundClient(ctx, databaseURL, "", parse, opts)
}

// newBoundClient keeps startup bounded by ctx while pgx reads password, service and
// TLS files. Those reads take no context, so a read that never completes keeps
// one goroutine blocked until it completes or the process exits. Whichever
// way preparation ends after ctx does, its result is dropped before options,
// validation or pool construction run.
func newBoundClient(ctx context.Context, databaseURL, schema string, parse func(string) (*pgxpool.Config, error), opts []Option) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("postgres: configure pool: %w", err)
	}
	// The buffer lets the goroutine send exactly once and exit even after the
	// caller has stopped waiting.
	prepared := make(chan preparedConfig, 1)
	go func() {
		config, err := parse(databaseURL)
		prepared <- preparedConfig{config: config, err: err}
	}()
	var result preparedConfig
	select {
	case <-ctx.Done():
	case result = <-prepared:
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("postgres: configure pool: %w", err)
	}
	if result.err != nil {
		return nil, configurationError(result.err)
	}
	config := result.config
	if err := checkSettingNames(config.ConnConfig.RuntimeParams); err != nil {
		return nil, err
	}
	for _, opt := range opts {
		opt(config)
	}
	// Close the socket of a lost pooled connection when the pool drops it, so
	// its locks do not outlive the caller. An option's BeforeClose runs after.
	config.BeforeClose = endLostPooledSession(config.BeforeClose)
	// Every connection, pooled or dedicated, must exchange text as UTF-8. The
	// check runs before an option's hook and before the schema binding.
	config.ConnConfig.AfterConnect = requireUTF8Session(config.ConnConfig.AfterConnect)
	started := limitLaterConnects(config, databaseURL)
	if config.HealthCheckPeriod <= 0 {
		return nil, &configError{detail: "pool_health_check_period must be greater than zero"}
	}
	prefix := ""
	if schema != "" {
		if bindErr := bindMetadataSchemaConfig(ctx, config, schema); bindErr != nil {
			return nil, bindErr
		}
		prefix = pgx.Identifier{schema}.Sanitize() + "."
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("postgres: configure pool: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		if errors.Is(err, ErrMetadataSchema) {
			// Only a session whose first usable schema is not the bound schema is
			// refused here; the driver text for that refused connection carries
			// host, user and database values.
			return nil, errors.Join(&metadataSchemaError{detail: "the schema is not usable on a new connection; check that it exists and that the login has USAGE on it"}, ctx.Err())
		}
		return nil, connectFailure(ctx, "ping", err)
	}
	started.Store(true)
	slog.InfoContext(ctx, "postgres connected")
	// Startup used the raw pool for its own ping; every later caller gets the
	// pool that reports connection failures by class.
	broadSearches := newConnectionShare(config.MaxConns, broadSearchPart)
	wrapped := &Pool{Pool: pool, broadSearches: broadSearches}
	return &Client{
		Pool:             wrapped,
		GenerationLedger: GenerationLedger{db: wrapped, prefix: prefix},
		writerSlots:      make(chan struct{}, config.MaxConns),
		legacy:           legacySlots{limit: legacyBound(int(config.MaxConns), 0)},
		broadSearches:    broadSearches,
		admissions:       newConnectionShare(config.MaxConns, admissionPart),
		metadataChanges:  newConnectionShare(config.MaxConns, metadataChangePart),
		metadataSchema:   schema,
	}, nil
}

// limitLaterConnects applies laterConnectTimeout to the connections that the
// pool opens once the returned flag is set. Start-up keeps the time its context
// allows, because the first connection may have to wake a paused database. A
// configured connect_timeout replaces the limit, including 0, which leaves the
// limit to pgxpool. An option's BeforeConnect runs after.
func limitLaterConnects(config *pgxpool.Config, databaseURL string) *atomic.Bool {
	started := new(atomic.Bool)
	if config.ConnConfig.ConnectTimeout > 0 || os.Getenv("PGCONNECT_TIMEOUT") != "" || strings.Contains(databaseURL, "connect_timeout") {
		return started
	}
	next := config.BeforeConnect
	config.BeforeConnect = func(ctx context.Context, connection *pgx.ConnConfig) error {
		if started.Load() {
			connection.ConnectTimeout = laterConnectTimeout
		}
		if next == nil {
			return nil
		}
		return next(ctx, connection)
	}
	return started
}

func poolConfig(url string) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	connection, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if _, ok := connection.RuntimeParams["pool_max_conns"]; !ok {
		config.MaxConns = 16
	}
	// A statement_timeout connection setting wins over options and the default,
	// because PostgreSQL applies it after the options switches. A timeout set only
	// in options (or PGOPTIONS) replaces the default. An empty value counts as
	// absent.
	params := config.ConnConfig.RuntimeParams
	switch {
	case params["statement_timeout"] != "":
	case serverOptionsSet(params["options"], "statement_timeout"):
		delete(params, "statement_timeout")
	default:
		params["statement_timeout"] = "30000"
	}
	config.ConnConfig.DialFunc = addressFreeDial(config.ConnConfig.DialFunc)
	// A startup parameter overrides the client encoding of the role, the
	// database and the server. An empty value is refused by the server, so it
	// counts as absent.
	if config.ConnConfig.RuntimeParams["client_encoding"] == "" {
		config.ConnConfig.RuntimeParams["client_encoding"] = clientEncoding
	}
	return config, nil
}

// InsertDocument inserts a document record.
func (c *Client) InsertDocument(ctx context.Context, doc domain.Document) error {
	metadataJSON, err := json.Marshal(doc.Metadata)
	if err != nil {
		return fmt.Errorf("postgres: encode document metadata: %w", err)
	}
	// Extract doc_type from metadata for the dedicated column.
	docType := domain.DefaultDocType
	if doc.Metadata != nil {
		if dt, ok := doc.Metadata["doc_type"]; ok {
			if s, ok := dt.(string); ok && s != "" {
				docType = s
			}
		}
	}
	result, err := c.Pool.Exec(ctx,
		`INSERT INTO documents (id, content, content_preview, metadata, chunk_count, file_name, file_type, s3_key, doc_type)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (id) DO NOTHING`,
		string(doc.ID), doc.Content, doc.ContentPreview, metadataJSON, doc.ChunkCount, doc.FileName, doc.FileType, doc.S3Key, docType,
	)
	if err != nil {
		return fmt.Errorf("postgres: insert document %s: %w", doc.ID, err)
	}
	if result.RowsAffected() == 0 {
		return domain.ErrDocumentExists
	}
	return nil
}

// InsertChunks inserts chunk metadata records.
func (c *Client) InsertChunks(ctx context.Context, chunks []domain.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin chunk batch: %w", err)
	}
	defer rollbackFencedWriterTx(ctx, tx)

	for _, ch := range chunks {
		err := upsertChunk(ctx, tx, ch)
		if err != nil {
			return fmt.Errorf("postgres: insert chunk %s: %w", ch.ID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit chunk batch: %w", err)
	}
	return nil
}

func upsertChunk(ctx context.Context, tx pgx.Tx, ch domain.Chunk) error {
	const update = ` ON CONFLICT (id) DO UPDATE SET text=EXCLUDED.text, token_count=EXCLUDED.token_count, chunk_index=EXCLUDED.chunk_index`
	args := []any{string(ch.ID), string(ch.DocumentID), ch.Index, ch.Text, ch.TokenCount}
	marks := encodeSourceLineBoundaries(ch.Text, ch.SourceLineBoundaries)
	if marks == nil {
		_, err := tx.Exec(ctx, `INSERT INTO chunks (id, document_id, chunk_index, text, token_count)
			VALUES ($1, $2, $3, $4, $5)`+update, args...)
		return err
	}
	var stored bool
	err := tx.QueryRow(ctx, `INSERT INTO chunks (id, document_id, chunk_index, text, token_count, source_line_boundaries)
		VALUES ($1, $2, $3, $4, $5, $6)`+update+`, source_line_boundaries=EXCLUDED.source_line_boundaries
		RETURNING source_line_boundaries IS NOT NULL`, append(args, marks)...).Scan(&stored)
	if err != nil || stored {
		return err
	}
	// A body replacement can legitimately have the same offsets. The trigger
	// clears identical offsets on replacement, so restore them while holding
	// the row lock acquired by the upsert.
	_, err = tx.Exec(ctx, `UPDATE chunks SET source_line_boundaries=$2 WHERE id=$1`, string(ch.ID), marks)
	return err
}

// UpdateDocumentStatus sets the status of a document (e.g. "completed", "failed").
func (c *Client) UpdateDocumentStatus(ctx context.Context, id domain.DocumentID, status string) error {
	_, err := c.Pool.Exec(ctx,
		`UPDATE documents SET status = $1 WHERE id = $2`,
		status, string(id),
	)
	if err != nil {
		return fmt.Errorf("postgres: update document status %s: %w", id, err)
	}
	return nil
}

// GetDocument retrieves a document by ID.
func (c *Client) GetDocument(ctx context.Context, id domain.DocumentID) (*domain.Document, error) {
	var doc domain.Document
	var docID string
	var metadataJSON []byte
	err := c.Pool.QueryRow(ctx,
		`SELECT id, content, metadata, chunk_count, s3_key, COALESCE(incarnation,id)::text FROM documents WHERE id = $1 AND status <> 'deleting'`,
		string(id),
	).Scan(&docID, &doc.Content, &metadataJSON, &doc.ChunkCount, &doc.S3Key, &doc.Incarnation)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("postgres: get document %s: %w", id, err)
	}
	doc.ID = domain.DocumentID(docID)
	if len(metadataJSON) > 0 {
		if err := decodeMetadata(metadataJSON, &doc.Metadata); err != nil {
			return nil, fmt.Errorf("postgres: decode document metadata: %w", err)
		}
	}
	return &doc, nil
}

// GetDocumentS3Key retrieves the s3_key for a document. Returns nil if no file is stored.
func (c *Client) GetDocumentS3Key(ctx context.Context, id domain.DocumentID) (*string, error) {
	var s3Key *string
	err := c.Pool.QueryRow(ctx,
		`SELECT s3_key FROM documents WHERE id = $1 AND status <> 'deleting'`,
		string(id),
	).Scan(&s3Key)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("postgres: get document s3 key %s: %w", id, err)
	}
	return s3Key, nil
}

// ListDocuments returns a lightweight reference for every stored document, used
// for reconciliation with caller-owned records.
func (c *Client) ListDocuments(ctx context.Context) ([]domain.DocumentRef, error) {
	rows, err := c.Pool.Query(ctx, `SELECT id, doc_type, s3_key FROM documents WHERE status <> 'deleting'`)
	if err != nil {
		return nil, fmt.Errorf("postgres: list documents: %w", err)
	}
	defer rows.Close()
	var out []domain.DocumentRef
	for rows.Next() {
		var ref domain.DocumentRef
		if err := rows.Scan(&ref.ID, &ref.DocType, &ref.S3Key); err != nil {
			return nil, fmt.Errorf("postgres: scan document ref: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// DeleteDocument deletes a document by ID. Chunks and fingerprints cascade via FK.
func (c *Client) DeleteDocument(ctx context.Context, id domain.DocumentID) error {
	_, err := c.removeDocument(ctx, id, `DELETE FROM documents WHERE id = $1`, string(id))
	if err != nil {
		return fmt.Errorf("postgres: delete document %s: %w", id, err)
	}
	return nil
}

// CheckLiveVectorRemoval checks the live row before legacy external cleanup
// and settles an expired mutation left by a failed job.
func (c *Client) CheckLiveVectorRemoval(ctx context.Context, doc *domain.Document) error {
	tx, err := c.beginRemoval(ctx)
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	var allowed, failed bool
	err = tx.QueryRow(ctx, `SELECT scoped_vectors OR NOT vector_mutation_pending,status='failed'
		FROM documents WHERE id=$1 AND COALESCE(incarnation,id)=$2 AND status<>'deleting' FOR UPDATE`, doc.ID, doc.Incarnation).Scan(&allowed, &failed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrLiveVectorMutation
	}
	if err != nil {
		return err
	}
	if !allowed && failed {
		allowed, err = settleExpiredVectorMutation(ctx, tx, doc.ID)
		if err != nil {
			return err
		}
	}
	if !allowed {
		return domain.ErrLiveVectorMutation
	}
	return commitWriterSQL(ctx, tx)
}

// RemoveLiveDocument rechecks the observed row while deleting it. It leaves its
// job intact when an untagged worker owns a pending vector operation, and it
// never removes a document whose checkpointed deletion has begun.
func (c *Client) RemoveLiveDocument(ctx context.Context, doc *domain.Document) error {
	tag, err := c.removeDocument(ctx, doc.ID, `DELETE FROM documents WHERE id=$1 AND COALESCE(incarnation,id)=$2 AND status<>'deleting'
		AND (scoped_vectors OR NOT vector_mutation_pending)`, doc.ID, doc.Incarnation)
	if err == nil && tag.RowsAffected() != 1 {
		return domain.ErrLiveVectorMutation
	}
	return err
}

// CheckFingerprint checks whether an upload with this fingerprint and without an ID has a stored document to match. It
// takes no lock, and the acceptance of the upload decides. Any match will do, so the search ends with the first one.
func (c *Client) CheckFingerprint(ctx context.Context, fingerprint string) (domain.DocumentID, bool, error) {
	var docID string
	err := c.Pool.QueryRow(ctx,
		`SELECT id::text FROM (
			SELECT d.id FROM `+contentEntry+` WHERE f.fingerprint=$1 AND `+matchableEntry+`
			UNION ALL SELECT d.id FROM `+contentCopies+` WHERE f.fingerprint=$1 AND `+matchableCopy+`
		) m LIMIT 1`,
		fingerprint,
	).Scan(&docID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("postgres: check fingerprint: %w", err)
	}
	return domain.DocumentID(docID), true, nil
}

// StoreFingerprint records a document fingerprint.
func (c *Client) StoreFingerprint(ctx context.Context, fingerprint, docID string) error {
	_, err := c.Pool.Exec(ctx,
		`INSERT INTO document_fingerprints (fingerprint, document_id)
		 VALUES ($1, $2)
		 ON CONFLICT (fingerprint) DO NOTHING`,
		fingerprint, docID,
	)
	if err != nil {
		return fmt.Errorf("postgres: store fingerprint: %w", err)
	}
	return nil
}

// Ping verifies the database connection.
func (c *Client) Ping(ctx context.Context) error {
	return c.Pool.Ping(ctx)
}

// Close shuts down the connection pool.
func (c *Client) Close(_ context.Context) error {
	c.Pool.Close()
	return nil
}
