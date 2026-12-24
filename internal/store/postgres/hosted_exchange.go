package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrExchangeUnconfirmed reports a commit without an answer. The document has its
// earlier chunks or the new ones, and the vectors of both have to stay.
var ErrExchangeUnconfirmed = errors.New("postgres: the exchange of chunks was not confirmed")

// VectorForm is the way in which the hosted vectors of a document are named.
type VectorForm int

const (
	// BareVectors have the IDs of their chunks. Every write uses the same ones.
	BareVectors VectorForm = iota
	// TaggedVectors carry the incarnation and the attempt that wrote them.
	TaggedVectors
	// ManifestVectors carry a revision that a manifest records.
	ManifestVectors
)

// HostedDocument is a stored document with the identity of its vectors in a
// hosted index.
type HostedDocument struct {
	*StoredDocument
	Form VectorForm
	// Version is the published attempt or revision, which names the current vectors.
	Version string
	// Tenant owns the document in the grant catalog. It is empty without an owner.
	Tenant string
	// Unfinished is set when an exchange ended without removing the vectors that it
	// replaced or did not publish.
	Unfinished bool
	// Busy is set while the record of another exchange of tagged vectors is open. Its command can also have been
	// killed a moment ago. No other exchange can begin until the record has ended.
	Busy bool
}

// HostedExchange records that new vectors of a completed document are written next
// to its current ones, from before the first request until the last vector that
// does not count is removed.
//
// For tagged vectors the record is the claim that an ingestion attempt makes for
// each of its requests. An exchange holds one claim all the time, because between
// two requests its vectors belong to no published attempt, and an orphan cleanup
// removes such vectors when no claim is open. For manifests it is the write intent
// of a revision, which every cleanup keeps.
type HostedExchange struct {
	// Version is the attempt or revision of the new vectors.
	Version   string
	doc       *HostedDocument
	hold      time.Duration
	published bool
}

const unfinishedClaim = `(d.vector_mutation_pending AND d.vector_mutation_until<=clock_timestamp())`

// unfinishedExchange selects documents whose exchange was interrupted.
func (c *Client) unfinishedExchange() string { return c.exchangeRecord(unfinishedClaim) }

// openExchange also selects documents whose exchange still has a live claim.
func (c *Client) openExchange() string { return c.exchangeRecord(`d.vector_mutation_pending`) }

// exchangeRecord adds the records of manifests to a condition on the claim. Only a
// client with manifests may read their table.
func (c *Client) exchangeRecord(claim string) string {
	if !c.hostedManifests.Load() {
		return claim
	}
	return `(` + claim + ` OR EXISTS (SELECT 1 FROM hosted_vector_manifests m WHERE m.document_id=d.id AND m.state='writing'))`
}

// LoadHostedDocument reads a completed document and the identity of its vectors. It
// returns nil like LoadStoredDocument, and for a document whose owner is gone.
func (c *Client) LoadHostedDocument(ctx context.Context, id string) (*HostedDocument, error) {
	stored, err := c.LoadStoredDocument(ctx, id)
	if err != nil || stored == nil {
		return nil, err
	}
	doc := HostedDocument{StoredDocument: stored}
	revision := `''`
	if c.hostedManifests.Load() {
		revision = `COALESCE((SELECT active_revision_id::text FROM hosted_vector_revisions WHERE document_id=d.id),'')`
	}
	var scoped, manifested, assigned bool
	var attempt, active string
	// The exchange compares the chunks and the completion again, so a change between
	// the two reads is found there.
	err = c.Pool.QueryRow(ctx, `SELECT d.scoped_vectors,NOT hosted_vector_revision_visible(d.id,NULL),d.grant_catalog_assigned,
			COALESCE(d.vector_attempt::text,''),`+revision+`,`+c.unfinishedExchange()+`,
			d.vector_mutation_pending AND NOT `+unfinishedClaim+`
		FROM documents d WHERE d.id=$1::uuid AND COALESCE(d.incarnation,d.id)=$2::uuid AND `+eligibleDocument, id, stored.Incarnation).
		Scan(&scoped, &manifested, &assigned, &attempt, &active, &doc.Unfinished, &doc.Busy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: read the vector identity of document %s: %w", id, err)
	}
	switch {
	case manifested:
		doc.Form, doc.Version = ManifestVectors, active
	case scoped:
		doc.Form, doc.Version = TaggedVectors, attempt
	}
	if assigned {
		// Only an assigned document needs the catalog, so other logins need no right on it.
		if doc.Tenant, err = documentTenant(ctx, c.Pool, id, stored.Incarnation); err != nil || doc.Tenant == "" {
			return nil, err
		}
	}
	return &doc, nil
}

// beginExchangeStep starts a transaction that changes the record of an exchange. It
// reads the writer gate, so that nothing is published after a freeze that ended
// because the session of RunVectorExchange was lost. It leaves out freezeTurn: a
// freeze that waits for that session would never end if this transaction waited for
// the freeze. The gate itself shares its lock with the session and does not wait.
func (c *Client) beginExchangeStep(ctx context.Context) (pgx.Tx, error) {
	return beginFencedWriterTx(ctx, c.Pool.BeginTx, c.gateWriter)
}

// BeginHostedExchange records the exchange before the first request to the index.
// The chunks carry the IDs of the new vectors of a manifest. It returns nil when
// the document is no longer the one that was read, or another command works on it.
// The record of tagged vectors counts for the time hold after each renewal.
func (c *Client) BeginHostedExchange(ctx context.Context, doc *HostedDocument, version string, chunks []domain.Chunk, hold time.Duration) (*HostedExchange, error) {
	if doc.Form == BareVectors {
		return nil, errors.New("postgres: an exchange needs vectors with an attempt or a revision")
	}
	if id, err := uuid.Parse(version); err != nil || id.String() != version || version == doc.Version {
		return nil, errors.New("postgres: an exchange needs a new version")
	}
	tx, err := c.beginExchangeStep(ctx)
	if err != nil {
		return nil, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if current, holdErr := holdStoredDocument(ctx, tx, doc.StoredDocument, "NO KEY UPDATE"); holdErr != nil || !current {
		return nil, holdErr
	}
	if same, digestErr := sameStoredChunks(ctx, tx, doc.StoredDocument); digestErr != nil || !same {
		return nil, digestErr
	}
	if doc.Form == ManifestVectors {
		err = insertVectorManifest(ctx, tx, exchangeManifest(doc, version, chunks))
	} else {
		var claimed bool
		if claimed, err = claimHostedExchange(ctx, tx, doc, version, hold); err == nil && !claimed {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if err = commitWriterSQL(ctx, tx); err != nil {
		return nil, fmt.Errorf("postgres: record a vector exchange: %w", err)
	}
	return &HostedExchange{Version: version, doc: doc, hold: hold}, nil
}

// claimHostedExchange takes the claim of a tagged document. One that another
// command left open counts as a write without a known result. It takes none when
// another attempt was published since the document was read, because the caller
// deletes all attempts but the one that it knows.
func claimHostedExchange(ctx context.Context, tx pgx.Tx, doc *HostedDocument, claim string, hold time.Duration) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE documents SET vector_mutation_uncertain=vector_mutation_uncertain OR vector_mutation_pending,
		vector_delete_uncertain=vector_delete_uncertain OR (vector_mutation_pending AND vector_mutation_deletes),
		vector_mutation_pending=TRUE,vector_mutation_deletes=FALSE,vector_mutation_claim=$2,
		vector_mutation_until=clock_timestamp()+make_interval(secs=>$3)
		WHERE id=$1 AND (vector_mutation_until IS NULL OR vector_mutation_until<=clock_timestamp())
		AND vector_attempt IS NOT DISTINCT FROM NULLIF($4,'')::uuid`, string(doc.ID), claim, hold.Seconds(), doc.Version)
	if err != nil {
		return false, fmt.Errorf("postgres: claim the vectors of document %s: %w", doc.ID, err)
	}
	return tag.RowsAffected() == 1, nil
}

func exchangeManifest(doc *HostedDocument, revision string, chunks []domain.Chunk) domain.VectorManifest {
	manifest := domain.VectorManifest{
		RevisionID: revision, DocumentID: doc.ID, Incarnation: doc.Incarnation, LeaseToken: revision,
		Collection: doc.Collection, IDPrefix: domain.RevisionVectorPrefix(doc.ID, revision),
	}
	for _, chunk := range chunks {
		manifest.VectorIDs = append(manifest.VectorIDs, chunk.VectorID)
		manifest.ChunkIDs = append(manifest.ChunkIDs, string(chunk.ID))
	}
	return manifest
}

// RenewHostedExchange is called before each request to the index. It reports false
// when the exchange has to stop: a deletion of the document has begun, or the
// record has ended.
func (c *Client) RenewHostedExchange(ctx context.Context, e *HostedExchange) (bool, error) {
	if e.doc.Form == ManifestVectors {
		var open bool
		err := c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM hosted_vector_manifests WHERE revision_id=$1 AND state=$2)
			AND NOT document_deletion_reserved($3)`, e.Version, e.manifestState(), string(e.doc.ID)).Scan(&open)
		if err != nil {
			return false, fmt.Errorf("postgres: read a vector exchange: %w", err)
		}
		return open, nil
	}
	tag, err := execWriterSQL(ctx, c.Pool, `UPDATE documents SET vector_mutation_until=clock_timestamp()+make_interval(secs=>$3)
		WHERE id=$1 AND status='completed' AND vector_mutation_claim=$2 AND vector_mutation_until>clock_timestamp()
		AND NOT document_deletion_reserved(id)`, string(e.doc.ID), e.Version, e.hold.Seconds())
	if err != nil {
		return false, fmt.Errorf("postgres: renew a vector exchange: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (e *HostedExchange) manifestState() string {
	if e.published {
		return "active"
	}
	return "writing"
}

// PublishHostedExchange replaces the chunks of the document and makes the new
// vectors the current ones, in one transaction. A search accepts only vectors of
// the published attempt or revision, so it finds either the earlier chunks or the
// new ones. It reports false, and changes nothing, when the document or the record
// is no longer that of this exchange. Chunks change only under a record, so those
// that BeginHostedExchange compared are still the stored ones.
//
// The record of tagged vectors stays open for the earlier ones. The earlier
// revision of a manifest waits for the sweeper from here on.
func (c *Client) PublishHostedExchange(ctx context.Context, e *HostedExchange, chunks []domain.Chunk, observation domain.IndexObservation) (bool, error) {
	tx, err := c.beginExchangeStep(ctx)
	if err != nil {
		return false, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	doc := e.doc
	if current, holdErr := holdStoredDocument(ctx, tx, doc.StoredDocument, "NO KEY UPDATE"); holdErr != nil || !current {
		return false, holdErr
	}
	if doc.Form == ManifestVectors {
		// The activation needs the intent of this exchange, which another command can have retired.
		var writing bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM hosted_vector_manifests WHERE revision_id=$1 AND state='writing' FOR UPDATE)`, e.Version).Scan(&writing); err != nil {
			return false, fmt.Errorf("postgres: lock a vector manifest: %w", err)
		}
		if !writing {
			return false, nil
		}
		job := domain.Job{Document: domain.Document{ID: doc.ID}, Incarnation: doc.Incarnation, LeaseToken: e.Version, RevisionID: e.Version}
		if activateErr := activateVectorManifest(ctx, tx, job); activateErr != nil {
			return false, activateErr
		}
	}
	if err = replaceChunkRows(ctx, tx, doc.ID, chunks); err != nil {
		return false, fmt.Errorf("postgres: exchange chunks: %w", err)
	}
	stamped := slices.ContainsFunc(chunks, func(chunk domain.Chunk) bool { return chunk.VectorIncarnation != "" })
	// The claim is tested last, because the chunks can take a while.
	tableRows, args := setTableRows(chunks, string(doc.ID), len(chunks), !doc.TextOutdated, c.extractionVersion(doc.FileType), string(observation.Visibility), observation.ObservedAt,
		stamped, e.Version, doc.Form == TaggedVectors, e.hold.Seconds())
	tag, err := tx.Exec(ctx, `UPDATE documents SET chunk_count=$2`+tableRows+`,updated_at=statement_timestamp(),
			extraction_version=CASE WHEN $3 THEN $4 ELSE extraction_version END,
			index_visibility=NULLIF($5,''),index_visibility_observed_at=$6,vector_incarnation_required=$7,
			vector_attempt=CASE WHEN scoped_vectors THEN $8::uuid END,
			vector_mutation_deletes=$9,vector_mutation_until=CASE WHEN $9 THEN clock_timestamp()+make_interval(secs=>$10) ELSE vector_mutation_until END
		WHERE id=$1 AND (NOT $9 OR vector_mutation_claim=$8::uuid AND vector_mutation_until>clock_timestamp())`, args...)
	if err != nil {
		return false, fmt.Errorf("postgres: record exchanged chunks: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	if err = commitWriterSQL(ctx, tx); err != nil {
		if sqlMutationUnconfirmed(err) {
			return false, fmt.Errorf("%w: %w", ErrExchangeUnconfirmed, err)
		}
		return false, fmt.Errorf("postgres: commit exchanged chunks: %w", err)
	}
	e.published = true
	return true, nil
}

// OthersCleanUp reports whether the vectors that an ended exchange leaves are removed without it: those of a manifest
// by the sweeper, and those of a deleted document by its deletion. The record of tagged vectors can also have ended by
// itself. It then has to stay, so that another run finds the document.
func (c *Client) OthersCleanUp(ctx context.Context, e *HostedExchange) (cleaned bool, err error) {
	if e.doc.Form == ManifestVectors {
		return true, nil
	}
	err = c.Pool.QueryRow(ctx, `SELECT document_deletion_reserved($1) OR NOT EXISTS (SELECT 1 FROM documents WHERE id=$1 AND COALESCE(incarnation,id)=$2::uuid)`,
		string(e.doc.ID), e.doc.Incarnation).Scan(&cleaned)
	if err != nil {
		return false, fmt.Errorf("postgres: read document deletion: %w", err)
	}
	return cleaned, nil
}

// EndHostedExchange closes the record after the last request. unknown says that a
// request had no clear answer, so that a later deletion keeps the document ID
// reserved, as after such a request of an ingestion attempt. A claim that has
// ended stays in the row: the caller could not send its last requests, so the next
// one has to find the document. The revision of an exchange that was not published
// goes to the sweeper.
func (c *Client) EndHostedExchange(ctx context.Context, e *HostedExchange, unknown bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writerOperationCompletionTimeout)
	defer cancel()
	if e.doc.Form == ManifestVectors {
		if e.published {
			return nil
		}
		return withBoundedTx(ctx, c.Pool.BeginTx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			return abandonAttemptManifest(ctx, tx, string(e.doc.ID), e.Version)
		})
	}
	// No row is left after a deletion, or when another command took over an expired claim.
	_, err := execWriterSQL(ctx, c.Pool, `UPDATE documents SET vector_mutation_pending=FALSE,vector_mutation_claim=NULL,vector_mutation_until=NULL,
		vector_mutation_uncertain=vector_mutation_uncertain OR $3,vector_delete_uncertain=vector_delete_uncertain OR (vector_mutation_deletes AND $3),
		vector_mutation_deletes=FALSE WHERE id=$1 AND vector_mutation_claim=$2 AND vector_mutation_until>clock_timestamp()`, string(e.doc.ID), e.Version, unknown)
	if err != nil {
		return fmt.Errorf("postgres: close a vector exchange: %w", err)
	}
	return nil
}

// ResumeHostedExchange takes over the record of an interrupted exchange, so that the
// caller can remove the vectors of tagged attempts that are not published. Intents
// of manifests go to the sweeper at once. It returns nil when nothing is left for
// the caller.
func (c *Client) ResumeHostedExchange(ctx context.Context, doc *HostedDocument, hold time.Duration) (*HostedExchange, error) {
	tx, err := c.beginExchangeStep(ctx)
	if err != nil {
		return nil, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if current, holdErr := holdStoredDocument(ctx, tx, doc.StoredDocument, "NO KEY UPDATE"); holdErr != nil || !current {
		return nil, holdErr
	}
	resumed := &HostedExchange{Version: uuid.NewString(), doc: doc, hold: hold, published: true}
	if doc.Form == TaggedVectors {
		claimed, claimErr := claimHostedExchange(ctx, tx, doc, resumed.Version, hold)
		if claimErr != nil || !claimed {
			return nil, claimErr
		}
	} else {
		resumed = nil
		if _, err = retireAbandonedManifests(ctx, tx, string(doc.ID), 0); err != nil {
			return nil, err
		}
	}
	if err = commitWriterSQL(ctx, tx); err != nil {
		return nil, fmt.Errorf("postgres: resume a vector exchange: %w", err)
	}
	return resumed, nil
}

// RetireAbandonedManifests gives the sweeper the write intents that interrupted
// exchanges left behind longer than age ago, and returns their number. An intent
// belongs to an exchange when its document is completed and has no job. One whose
// exchange still runs is safe too, because only a writing intent can be published.
func (c *Client) RetireAbandonedManifests(ctx context.Context, age time.Duration) (int64, error) {
	var retired int64
	err := withBoundedTx(ctx, c.Pool.BeginTx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) (err error) {
		retired, err = retireAbandonedManifests(ctx, tx, "", age)
		return err
	})
	return retired, err
}

func retireAbandonedManifests(ctx context.Context, tx pgx.Tx, document string, age time.Duration) (int64, error) {
	tag, err := tx.Exec(ctx, `
		WITH retired AS (
			UPDATE hosted_vector_manifests m SET state='retired',retired_at=statement_timestamp()
			 WHERE m.state='writing' AND ($1='' OR m.document_id=NULLIF($1,'')::uuid)
			   AND m.created_at<=statement_timestamp()-make_interval(secs=>$2)
			   AND EXISTS (SELECT 1 FROM documents d WHERE d.id=m.document_id AND d.status='completed')
			   AND NOT EXISTS (SELECT 1 FROM ingest_jobs j WHERE j.document_id=m.document_id)
			RETURNING revision_id,document_id,incarnation,collection,vector_namespace,id_prefix,vector_ids,retired_at
		)
		INSERT INTO hosted_vector_cleanups(revision_id,document_id,incarnation,collection,vector_namespace,id_prefix,vector_ids,next_attempt_at,retired_at,reason)
		SELECT revision_id,document_id,incarnation,collection,vector_namespace,id_prefix,vector_ids,statement_timestamp(),retired_at,'abandoned' FROM retired
		ON CONFLICT (revision_id) DO NOTHING`, document, age.Seconds())
	if err != nil {
		return 0, fmt.Errorf("postgres: retire abandoned vector manifests: %w", err)
	}
	return tag.RowsAffected(), nil
}

// exchangeColumns are the columns of a document that an exchange writes.
var exchangeColumns = []string{"chunk_count", "updated_at", "extraction_version", "index_visibility", "index_visibility_observed_at",
	"vector_attempt", "vector_incarnation_required", "vector_mutation_pending", "vector_mutation_uncertain", "vector_mutation_deletes",
	"vector_delete_uncertain", "vector_mutation_claim", "vector_mutation_until"}

// CheckHostedExchangeRights refuses a login that reads documents but cannot record
// or publish an exchange, like CheckExchangeRights.
func (c *Client) CheckHostedExchangeRights(ctx context.Context) error {
	tables, rights := []string{"chunks", "chunks"}, []string{"INSERT", "DELETE"}
	if c.hostedManifests.Load() {
		tables = append(tables, "hosted_vector_manifests", "hosted_vector_manifests", "hosted_vector_revisions", "hosted_vector_revisions", "hosted_vector_cleanups")
		rights = append(rights, "INSERT", "UPDATE", "INSERT", "UPDATE", "INSERT")
	}
	var missing []string
	err := c.Pool.QueryRow(ctx, `SELECT array_agg(need) FROM (
		SELECT 'UPDATE on documents' AS need WHERE NOT (SELECT bool_and(has_column_privilege('documents',name,'UPDATE')) FROM unnest($1::text[]) name)
		UNION ALL SELECT held||' on '||name FROM unnest($2::text[],$3::text[]) x(name,held)
		WHERE NOT CASE WHEN held='DELETE' THEN has_table_privilege(name,held) ELSE has_any_column_privilege(name,held) END) missing`,
		exchangeColumns, tables, rights).Scan(&missing)
	if err != nil {
		return fmt.Errorf("postgres: read the rights of the login: %w", err)
	}
	return missingRights(missing)
}

// RunVectorExchange holds the writer barrier while work exchanges vectors in a
// hosted index. A freeze waits for the end of work, so work should take documents
// that are ready. A freeze that waits already goes first.
func (c *Client) RunVectorExchange(ctx context.Context, work func(context.Context) error) error {
	check := func(ctx context.Context, tx pgx.Tx, schema string) error {
		if _, err := tx.Exec(ctx, freezeTurn); err != nil {
			return err
		}
		return c.gateWriterInSchema(ctx, tx, schema)
	}
	return c.runWriterOperation(ctx, domain.WriterOperationReconcile, "vector-exchange", check, func(ctx context.Context, _ pgx.Tx) error { return work(ctx) })
}
