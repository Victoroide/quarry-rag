package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// LegacyGeneration names the vector target used before generations existed.
const LegacyGeneration = domain.LegacyGeneration

// Generation states.
const (
	StateStaging  = "staging"
	StateVerified = "verified"
	StateActive   = "active"
	StateRetired  = "retired"
)

// Profile origins distinguish what a stored profile rests on.
const (
	OriginRecorded = "recorded"
	OriginAttested = "attested"
)

var (
	// ErrGenerationDrift marks a generation whose recorded identity differs from the requested one.
	ErrGenerationDrift = errors.New("vector generation identity drifted")
	// ErrFixtureReceipts marks a target switch that would leave an active evaluation fixture without a worker authorized to use its receipt.
	ErrFixtureReceipts = errors.New("active evaluation fixtures are bound to a different vector store")
	// ErrLiveTarget marks a write aimed at the active vector generation.
	ErrLiveTarget = errors.New("the active vector generation is protected from migration writes")
	// ErrGenerationCommitUnconfirmed marks a verification step whose COMMIT may have
	// reached the server but whose outcome the client could not confirm. The server may
	// have applied it.
	ErrGenerationCommitUnconfirmed = errors.New("vector generation commit not confirmed")
)

// ValidGenerationName reports whether name can identify a generation and name its table.
func ValidGenerationName(name string) bool { return domain.ValidGenerationName(name) }

// VectorTable returns the PostgreSQL table holding a generation's vectors.
func VectorTable(generation string) string { return domain.VectorTable(generation) }

// Generation is one vector target and the embedding profile it stores.
type Generation struct {
	Name           string
	Store          string
	Target         string
	Host           string
	Profile        domain.EmbeddingProfile
	Origin         string
	State          string
	CorpusDigest   string
	VerifiedAt     *time.Time
	Verification   json.RawMessage
	EverActive     bool
	PendingWrite   bool
	PendingWriteID uuid.NullUUID
}

// VectorState is the singleton coordinating generations and the writer freeze.
type VectorState struct {
	Active           string
	Frozen           bool
	FrozenAt         *time.Time
	FreezeGeneration string
	LegacyStore      string
	LegacyTarget     string
	LegacyHost       string
}

const maxReportedOpenDeletions = 20

// Quiesce reports whether stopped writers have settled.
type Quiesce struct {
	Frozen      bool
	Settled     bool
	RunningJobs int
	// UncommittedJobs counts the open transactions that have changed the job
	// queue. RunningJobs is never below it.
	UncommittedJobs int `json:"uncommitted_jobs,omitempty"`
	OpenDeletions   int
	OpenDeletionIDs []string `json:"open_deletion_ids,omitempty"`
}

// ActivationReadiness captures the writer state and target verification in one advisory snapshot.
type ActivationReadiness struct {
	Active           string
	FreezeGeneration string
	FrozenAt         *time.Time
	TargetState      string
	PendingWrite     bool
	CorpusDigest     string
	Quiesce          Quiesce
}

// ActivationQuiesceError reports why the locked activation check refused to switch.
type ActivationQuiesceError struct {
	Quiesce Quiesce
	Window  time.Duration
}

func (e *ActivationQuiesceError) Error() string {
	if !e.Quiesce.Settled {
		return fmt.Sprintf("postgres: the freeze is still settling; wait %s after freezing", e.Window)
	}
	return fmt.Sprintf("postgres: %d in-flight jobs%s and %d open deletions%s must finish before activation",
		e.Quiesce.RunningJobs, FormatUncommittedJobs(e.Quiesce.UncommittedJobs), e.Quiesce.OpenDeletions, FormatOpenDeletions(e.Quiesce.OpenDeletions, e.Quiesce.OpenDeletionIDs))
}

// FormatUncommittedJobs formats the number of open transactions that have
// changed the job queue for status and error messages.
func FormatUncommittedJobs(open int) string {
	if open <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d with an open transaction)", open)
}

// FormatOpenDeletions formats bounded open deletion document IDs for status and error messages.
func FormatOpenDeletions(total int, ids []string) string {
	if total <= 0 || len(ids) == 0 {
		return ""
	}
	summary := strings.Join(ids, ", ")
	if total > len(ids) {
		summary += fmt.Sprintf(", +%d more", total-len(ids))
	}
	return " (" + summary + ")"
}

// Quiet reports that a freeze is in force and nothing is still writing.
func (q Quiesce) Quiet() bool {
	return q.Frozen && q.Settled && q.RunningJobs == 0 && q.OpenDeletions == 0
}

// Checkpoint is the durable progress of one document in a target generation.
type Checkpoint struct {
	DocumentID     string
	SourceRevision string
	Incarnation    string
	ChunkIDs       []string
	Complete       bool
	Copied         int
	Embedded       int
}

func (g Generation) validate() error {
	if !ValidGenerationName(g.Name) {
		return fmt.Errorf("postgres: invalid generation name %q", g.Name)
	}
	if g.Store != "postgres" && g.Store != "pinecone" {
		return fmt.Errorf("postgres: generation store must be postgres or pinecone")
	}
	if g.Target == "" {
		return errors.New("postgres: generation target is required")
	}
	if (g.Store == "pinecone") != (g.Host != "") {
		return errors.New("postgres: a resolved host is required for Pinecone and applies only to Pinecone")
	}
	if g.Origin != OriginRecorded && g.Origin != OriginAttested {
		return fmt.Errorf("postgres: generation origin must be %q or %q", OriginRecorded, OriginAttested)
	}
	if err := g.Profile.Validate(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	return nil
}

type vectorPin struct {
	generation  string
	profileHash string
	// recordedText is set when the replica runs with other text settings than the
	// recorded profile names.
	recordedText string
}

// SetVectorGeneration names the generation for clients without a serving
// profile, such as fake-mode clients. A recorded profile requires a full pin.
func (c *Client) SetVectorGeneration(name string) {
	c.vectorPin.Store(&vectorPin{generation: name})
}

func (c *Client) servingPin() vectorPin {
	if pin := c.vectorPin.Load(); pin != nil {
		return *pin
	}
	return vectorPin{generation: LegacyGeneration}
}

// RecordedTextVersion returns the text settings of the recorded profile if the
// pinned replica runs with others, and otherwise "".
func (c *Client) RecordedTextVersion() string { return c.servingPin().recordedText }

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type ledgerDatabase interface {
	queryRower
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// GenerationLedger tracks write intent and completion in PostgreSQL.
type GenerationLedger struct {
	db ledgerDatabase
	// prefix qualifies the vector state and the generation registry. A fence's
	// ledger uses the fence's schema; the pool's ledger uses the bound metadata
	// schema, or is empty when the schema is resolved through the search path.
	prefix string
	// session is the fence session that owns the generation lock, or nil when
	// the ledger runs on the pool.
	session *pgx.Conn
}

func (c *Client) checkVectorWriterState(ctx context.Context, q queryRower) error {
	return c.checkVectorWriterStateInSchema(ctx, q, c.prefix)
}

func (c *Client) checkVectorWriterStateInSchema(ctx context.Context, q queryRower, schema string) error {
	mine := c.servingPin()
	if schema == "" && !c.vectorStateReady.Load() {
		// A schema older than migration 016 has no freeze to honor and only the legacy target.
		var present bool
		if err := q.QueryRow(ctx, `SELECT to_regclass('vector_state') IS NOT NULL`).Scan(&present); err != nil {
			return fmt.Errorf("postgres: read vector state: %w", err)
		}
		if !present {
			if mine.generation != LegacyGeneration {
				return fmt.Errorf("%w: replica serves %q, but no generation is recorded", domain.ErrGenerationMismatch, mine.generation)
			}
			if c.configuredAuthzMode() != "" {
				return fmt.Errorf("%w: configured replica requires vector state", domain.ErrGenerationMismatch)
			}
			return nil
		}
		c.vectorStateReady.Store(true)
	}
	var active, profileHash string
	var frozen bool
	if err := c.readWriterGate(ctx, q, schema, `active, frozen, profile_hash`, &active, &frozen, &profileHash); err != nil {
		return wrapGateRead(err)
	}
	if active != mine.generation || profileHash != "" && profileHash != mine.profileHash {
		return fmt.Errorf("%w: replica serves %q with profile %q, active is %q with profile %q", domain.ErrGenerationMismatch, mine.generation, mine.profileHash, active, profileHash)
	}
	if frozen {
		return domain.ErrWritersFrozen
	}
	return nil
}

func (c *Client) gateWriter(ctx context.Context, tx pgx.Tx) error {
	return c.gateWriterInSchema(ctx, tx, c.prefix)
}

func (c *Client) gateWriterInSchema(ctx context.Context, tx pgx.Tx, schema string) error {
	if err := c.checkVectorWriterStateInSchema(ctx, tx, schema); err != nil {
		return err
	}
	return c.checkAuthzMode(ctx, tx, `SELECT `+schema+`grant_catalog_corpus_authz_mode_shared()`)
}

// WritersOpen implements domain.WriterGate.
func (c *Client) WritersOpen(ctx context.Context) error {
	if err := c.checkVectorWriterState(ctx, c.Pool); err != nil {
		return err
	}
	return c.checkAuthzMode(ctx, c.Pool, c.corpusAuthzModeQuery())
}

var _ domain.WriterGate = (*Client)(nil)

// AcquireWriter holds the vector freeze and corpus mode barriers across a maintenance operation.
func (c *Client) AcquireWriter(ctx context.Context) (func(), error) {
	_, release, err := c.acquireWriterSession(ctx, c.gateWriter)
	return release, err
}

type writerTxBegin func(context.Context, pgx.TxOptions) (pgx.Tx, error)
type writerTxCheck func(context.Context, pgx.Tx) error

func beginFencedWriterTx(ctx context.Context, begin writerTxBegin, check writerTxCheck) (pgx.Tx, error) {
	tx, err := begin(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	if err = check(ctx, tx); err != nil {
		rollbackFencedWriterTx(ctx, tx)
		return nil, err
	}
	return tx, nil
}

// rollbackFencedWriterTx rolls back tx within five seconds, on a context that
// keeps the caller's values but not its cancellation. It is the default bound
// for transactions in this package; ingest job transactions use
// rollbackIngestTx. A rollback that PostgreSQL does not confirm in time closes
// the connection, and the server releases the transaction's locks when that
// session ends.
func rollbackFencedWriterTx(ctx context.Context, tx pgx.Tx) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(cleanupCtx)
}

// AcquireHeldRecoveryWriter holds the session barrier for legacy hosted hold
// recovery and provides an independent transaction for outcome read-back.
func (c *Client) AcquireHeldRecoveryWriter(ctx context.Context) (pgx.Tx, func(), error) {
	return c.acquireWriterSession(ctx, c.gateHeldRecoveryWriter)
}

func (c *Client) gateHeldRecoveryWriter(ctx context.Context, tx pgx.Tx) error {
	return c.gateHeldRecoveryWriterInSchema(ctx, tx, c.prefix)
}

func (c *Client) gateHeldRecoveryWriterInSchema(ctx context.Context, tx pgx.Tx, schema string) error {
	var active string
	var frozen bool
	if err := c.readWriterGate(ctx, tx, schema, `active, frozen`, &active, &frozen); err != nil {
		return wrapGateRead(err)
	}
	configured := c.servingPin().generation
	if !ValidGenerationName(active) || active != configured {
		return fmt.Errorf("%w: replica serves %q, active is %q", domain.ErrGenerationMismatch, configured, active)
	}
	if frozen {
		return domain.ErrWritersFrozen
	}
	return c.checkAuthzMode(ctx, tx, `SELECT `+schema+`grant_catalog_corpus_authz_mode()`)
}

func (c *Client) acquireWriterSession(ctx context.Context, check writerTxCheck) (pgx.Tx, func(), error) {
	tx, closeSession, returnSlot, err := c.openWriterSession(ctx, check)
	if err != nil {
		return nil, nil, err
	}
	return tx, func() {
		defer returnSlot()
		closeSession()
	}, nil
}

func (c *Client) openWriterSession(ctx context.Context, check writerTxCheck) (session pgx.Tx, closeSession, returnSlot func(), err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, nil, ctxErr
	}
	select {
	case c.writerSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, nil, ctx.Err()
	}
	returnSlot = func() { <-c.writerSlots }
	// The lock must not consume a pool connection while the operation uses
	// the pool for document metadata or while a freeze is waiting for it.
	conn, err := connectDedicated(ctx, c.Pool.Config().ConnConfig)
	if err != nil {
		returnSlot()
		return nil, nil, nil, err
	}
	tx, err := beginFencedWriterTx(ctx, conn.BeginTx, check)
	closeSession = sync.OnceFunc(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if tx != nil {
			_ = tx.Rollback(cleanupCtx)
		}
		// Checked after the rollback, which can itself lose the connection.
		endDedicatedSession(cleanupCtx, conn)
	})
	if err != nil {
		closeSession()
		returnSlot()
		return nil, nil, nil, err
	}
	return tx, closeSession, returnSlot, nil
}

var _ domain.WriterLocker = (*Client)(nil)

// VectorState reads the active generation and the freeze flag.
func (c *Client) VectorState(ctx context.Context) (VectorState, error) {
	return readVectorState(ctx, c.Pool, c.prefix)
}

func readVectorState(ctx context.Context, q queryRower, prefix string) (VectorState, error) {
	var s VectorState
	err := scanVectorState(q.QueryRow(ctx, `SELECT `+vectorStateColumns+` FROM `+prefix+`vector_state`), &s)
	if err != nil {
		return s, fmt.Errorf("postgres: read vector state: %w", err)
	}
	return s, nil
}

const vectorStateColumns = `active_generation, frozen, frozen_at, COALESCE(freeze_generation, ''),
 COALESCE(legacy_store, ''), COALESCE(legacy_target, ''), legacy_host`

func scanVectorState(row pgx.Row, state *VectorState) error {
	return row.Scan(&state.Active, &state.Frozen, &state.FrozenAt, &state.FreezeGeneration, &state.LegacyStore, &state.LegacyTarget, &state.LegacyHost)
}

// Generation returns a registered generation, or nil when it is not registered.
func (c *Client) Generation(ctx context.Context, name string) (*Generation, error) {
	return readGeneration(ctx, c.Pool, c.prefix, name, "")
}

// readGeneration reads a registered generation from the registry in the schema
// prefix names, or through the search path when prefix is empty.
func readGeneration(ctx context.Context, q queryRower, prefix, name, lock string) (*Generation, error) {
	var g Generation
	var profile []byte
	var digest *string
	err := q.QueryRow(ctx, `SELECT name, store, target, host, profile, profile_origin, state, corpus_digest, verified_at, COALESCE(verification, 'null'::jsonb), ever_active, pending_write, pending_write_id
 FROM `+prefix+`vector_generations WHERE name=$1 `+lock, name).Scan(&g.Name, &g.Store, &g.Target, &g.Host, &profile, &g.Origin, &g.State, &digest, &g.VerifiedAt, &g.Verification, &g.EverActive, &g.PendingWrite, &g.PendingWriteID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: read generation %q: %w", name, err)
	}
	if err = json.Unmarshal(profile, &g.Profile); err != nil {
		return nil, fmt.Errorf("postgres: decode generation %q profile: %w", name, err)
	}
	if digest != nil {
		g.CorpusDigest = *digest
	}
	return &g, nil
}

// RegisterGeneration records a generation, or confirms that an existing record
// is identical. A different store, target or profile fails closed.
func (c *Client) RegisterGeneration(ctx context.Context, g Generation) (Generation, error) {
	if err := g.validate(); err != nil {
		return Generation{}, err
	}
	profile, err := json.Marshal(g.Profile)
	if err != nil {
		return Generation{}, fmt.Errorf("postgres: encode generation profile: %w", err)
	}
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return Generation{}, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if g.Name == LegacyGeneration {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock); err != nil {
			return Generation{}, fmt.Errorf("postgres: wait for admissions before attestation: %w", err)
		}
	}
	state, err := lockVectorState(ctx, tx, c.prefix)
	if err != nil {
		return Generation{}, err
	}
	if state.LegacyStore != "" {
		sameName := g.Store == state.LegacyStore && g.Target == state.LegacyTarget
		sameHost := g.Host == state.LegacyHost
		if g.Name == LegacyGeneration && (!sameName || !sameHost) ||
			g.Name != LegacyGeneration && (sameName || g.Host != "" && sameHost) {
			return Generation{}, fmt.Errorf("%w: %s %q and the recorded legacy target belong to different generations", ErrGenerationDrift, g.Store, g.Target)
		}
	}
	initial := StateStaging
	if state.Active == g.Name {
		initial = StateActive
	}
	tag, err := tx.Exec(ctx, `INSERT INTO vector_generations(name, store, target, host, profile, profile_hash, profile_origin, state, ever_active)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8='active') ON CONFLICT (name) DO NOTHING`, g.Name, g.Store, g.Target, g.Host, profile, g.Profile.Hash(), g.Origin, initial)
	if err != nil {
		if isUniqueViolation(err) {
			return Generation{}, fmt.Errorf("%w: target %s %q already belongs to another generation", ErrGenerationDrift, g.Store, g.Target)
		}
		return Generation{}, fmt.Errorf("postgres: register generation %q: %w", g.Name, err)
	}
	got, err := readGeneration(ctx, tx, c.prefix, g.Name, "")
	if err != nil {
		return Generation{}, err
	}
	if got.Store != g.Store || got.Target != g.Target || got.Host != g.Host || got.Profile.Hash() != g.Profile.Hash() {
		return Generation{}, fmt.Errorf("%w: generation %q is already registered with a different store, target or profile", ErrGenerationDrift, g.Name)
	}
	if initial == StateActive && tag.RowsAffected() != 0 {
		// The state lock drains synchronous mutations and prevents new claims.
		// Existing lease holders must finish before publishing the profile.
		var running bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ingest_jobs WHERE state='running')`).Scan(&running); err != nil {
			return Generation{}, fmt.Errorf("postgres: inspect job leases before attestation: %w", err)
		}
		if running {
			return Generation{}, errors.New("postgres: wait for in-flight jobs before attesting the active generation")
		}
		if _, err = tx.Exec(ctx, `UPDATE `+c.prefix+`vector_state SET active_profile_hash=$1`, g.Profile.Hash()); err != nil {
			return Generation{}, fmt.Errorf("postgres: publish attested profile: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Generation{}, err
	}
	return *got, nil
}

type legacyBindMode uint8

const (
	legacyBindExisting legacyBindMode = iota
	legacyBindAlways
	legacyBindExistingPostgresTable
)

// PinVectorGeneration fails closed unless the replica's configured generation
// is the active one and its target and embedding settings match the record. The
// text settings may differ, because they do not change what a vector means.
func (c *Client) PinVectorGeneration(ctx context.Context, generation, store, target, host string, configured domain.EmbeddingProfile) error {
	return c.pinVectorGeneration(ctx, generation, store, target, host, configured, legacyBindAlways)
}

// PinExistingVectorGeneration pins maintenance to the binding established by serving startup.
func (c *Client) PinExistingVectorGeneration(ctx context.Context, generation, store, target, host string, configured domain.EmbeddingProfile) error {
	return c.pinVectorGeneration(ctx, generation, store, target, host, configured, legacyBindExisting)
}

// PinCleanupVectorGeneration pins document cleanup to the active binding, binding
// an existing legacy chunk_vectors table on first PostgreSQL use.
func (c *Client) PinCleanupVectorGeneration(ctx context.Context, generation, store, target, host string, configured domain.EmbeddingProfile) error {
	return c.pinVectorGeneration(ctx, generation, store, target, host, configured, legacyBindExistingPostgresTable)
}

func (c *Client) pinVectorGeneration(ctx context.Context, generation, store, target, host string, configured domain.EmbeddingProfile, bindMode legacyBindMode) error {
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	switch bindMode {
	case legacyBindAlways:
		if generation == LegacyGeneration {
			if _, err = tx.Exec(ctx, `SELECT vector_bind_legacy($1,$2,$3)`, store, target, host); err != nil {
				return fmt.Errorf("postgres: bind legacy target: %w", err)
			}
		}
	case legacyBindExistingPostgresTable:
		if generation == LegacyGeneration && store == "postgres" && target == VectorTable(LegacyGeneration) {
			if _, err = tx.Exec(ctx, `SELECT vector_bind_legacy('postgres','chunk_vectors','')
FROM pg_attribute a
WHERE a.attrelid = to_regclass(format('%I.chunk_vectors', current_schema()))
  AND a.attname = 'embedding' AND NOT a.attisdropped AND a.atttypmod > 0
  AND a.atttypid = to_regtype('vector')`); err != nil {
				return fmt.Errorf("postgres: bind existing legacy vector table: %w", err)
			}
		}
	case legacyBindExisting:
	}
	pin, err := matchActiveVectorBinding(ctx, tx, c.prefix, generation, store, target, host, configured)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	c.vectorPin.Store(&pin)
	return nil
}

// GenerationProfileError is an ErrGenerationDrift between the profile recorded for
// a generation and the configured settings, which are given by their hashes.
type GenerationProfileError struct {
	Generation, Recorded, Configured string
	// Profile is the recorded profile, or nil when the login may not read it.
	Profile *domain.EmbeddingProfile
}

func (e *GenerationProfileError) Error() string {
	return fmt.Sprintf("%v: generation %q records profile %s, configured %s", ErrGenerationDrift, e.Generation, e.Recorded, e.Configured)
}

func (e *GenerationProfileError) Unwrap() error { return ErrGenerationDrift }

// acceptTextSettings returns the recorded text settings when the active profile
// differs from configured in nothing else. The caller's transaction holds the lock
// on the vector state. A login without the right to read the profile gets differs
// back, because a hash does not tell what is different.
func acceptTextSettings(ctx context.Context, q queryRower, prefix string, differs *GenerationProfileError, configured domain.EmbeddingProfile) (string, error) {
	registry := prefix + "vector_generations"
	// A refused SELECT would end the transaction, so the right is checked first.
	var readable bool
	if err := q.QueryRow(ctx, `SELECT has_column_privilege($1::text, 'name', 'SELECT') AND has_column_privilege($1::text, 'profile', 'SELECT')`,
		registry).Scan(&readable); err != nil {
		return "", fmt.Errorf("postgres: check the right to read the recorded profile: %w", err)
	}
	if !readable {
		return "", differs
	}
	var encoded []byte
	if err := q.QueryRow(ctx, `SELECT profile FROM `+registry+` WHERE name=$1`, differs.Generation).Scan(&encoded); err != nil {
		return "", fmt.Errorf("postgres: read the profile of generation %q: %w", differs.Generation, err)
	}
	var recorded domain.EmbeddingProfile
	if err := json.Unmarshal(encoded, &recorded); err != nil {
		return "", fmt.Errorf("postgres: decode generation %q profile: %w", differs.Generation, err)
	}
	if recorded.Hash() != differs.Recorded {
		return "", fmt.Errorf("%w: the profile of generation %q does not match its recorded hash", ErrGenerationDrift, differs.Generation)
	}
	if !recorded.SameEmbeddingSpace(configured) {
		differs.Profile = &recorded
		return "", differs
	}
	return recorded.ExtractionChunkVersion, nil
}

// matchActiveVectorBinding returns the pin of a process with the configured
// settings, or an error unless they match the active binding. Text settings may
// differ from the recorded ones.
func matchActiveVectorBinding(ctx context.Context, q queryRower, prefix, generation, store, target, host string, configured domain.EmbeddingProfile) (vectorPin, error) {
	pin := vectorPin{generation: generation, profileHash: configured.Hash()}
	err := checkActiveVectorBinding(ctx, q, prefix, generation, store, target, host, pin.profileHash)
	var differs *GenerationProfileError
	if errors.As(err, &differs) {
		// The writer gate compares the pin with the recorded hash in every
		// transaction. With its own hash the replica could start, but never write.
		pin.profileHash = differs.Recorded
		pin.recordedText, err = acceptTextSettings(ctx, q, prefix, differs, configured)
	}
	return pin, err
}

func checkActiveVectorBinding(ctx context.Context, q queryRower, prefix, generation, store, target, host, profileHash string) error {
	var active, activeHash, recordedStore, recordedTarget, recordedHost string
	err := q.QueryRow(ctx, `SELECT active, profile_hash, store, target, host FROM `+prefix+`vector_writer_state()`).
		Scan(&active, &activeHash, &recordedStore, &recordedTarget, &recordedHost)
	if err != nil {
		return fmt.Errorf("postgres: read active vector target: %w", err)
	}
	if active != generation {
		return fmt.Errorf("%w: configured generation %q, active generation %q", domain.ErrGenerationMismatch, generation, active)
	}
	if recordedStore == "" || recordedTarget == "" {
		return fmt.Errorf("%w: start a serving replica to bind the physical target", ErrGenerationDrift)
	}
	if recordedStore != store || recordedTarget != target || recordedHost != host {
		return fmt.Errorf("%w: generation %q targets %s %q (%s), configured %s %q (%s)", ErrGenerationDrift, generation, recordedStore, recordedTarget, recordedHost, store, target, host)
	}
	if activeHash != "" && activeHash != profileHash {
		return &GenerationProfileError{Generation: generation, Recorded: activeHash, Configured: profileHash}
	}
	return nil
}

// FreezeWriters pauses admission, job claims and deletions for a migration.
// It publishes the freeze only after admitted writes have crossed the barrier.
func (c *Client) FreezeWriters(ctx context.Context, generation string) error {
	if !ValidGenerationName(generation) {
		return fmt.Errorf("postgres: invalid generation name %q", generation)
	}
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout=0`); err != nil {
		return fmt.Errorf("postgres: configure writer drain: %w", err)
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock); err != nil {
		return fmt.Errorf("postgres: wait for admissions: %w", err)
	}
	resolveSchema := func() (string, error) {
		schema, schemaErr := c.writerOperationSchema(ctx, tx)
		if schemaErr != nil {
			return "", fmt.Errorf("postgres: resolve writer drain schema: %w", schemaErr)
		}
		if schema == "" {
			return "", errors.New("postgres: vector writer state is unavailable")
		}
		return schema, nil
	}
	// Resolve the gate and the state before reading vector_state, so an existing
	// shadow is refused as a schema mismatch even on a fresh connection.
	schema, schemaErr := resolveSchema()
	if schemaErr != nil {
		return schemaErr
	}
	// Admissions are blocked now, so no fixture can appear before the freeze is
	// published. The guard reads the state the freeze publishes to, through the
	// resolved schema and never through the search path.
	current, err := readVectorState(ctx, tx, schema)
	if err != nil {
		return err
	}
	if fixtureErr := requireServiceableFixtures(ctx, tx, schema, current.Active, generation); fixtureErr != nil {
		return fixtureErr
	}
	// The admission lock does not prevent DDL from changing name resolution
	// during the fixture check. Revalidate before acting on the initial schema.
	checkedSchema, schemaErr := resolveSchema()
	if schemaErr != nil {
		return schemaErr
	}
	if checkedSchema != schema {
		return errors.New("postgres: vector writer schema changed during fixture check")
	}
	// The locked row is the one the update below publishes to, so its freeze
	// generation explains a refusal without reading the state again.
	var operationsEnabled bool
	var lockedFreeze string
	if err = tx.QueryRow(ctx, `SELECT COALESCE((to_jsonb(s)->>'writer_operations_enabled')::boolean,FALSE), COALESCE(s.freeze_generation, '')
		FROM `+schema+`vector_state s WHERE singleton FOR UPDATE`).Scan(&operationsEnabled, &lockedFreeze); err != nil {
		return fmt.Errorf("postgres: lock writer state: %w", err)
	}
	if operationsEnabled {
		if err = checkWriterOperationsDrained(ctx, tx, schema); err != nil {
			return fmt.Errorf("postgres: drain writer operations: %w", err)
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE `+schema+`vector_state SET frozen=TRUE, frozen_at=CASE WHEN frozen THEN frozen_at ELSE clock_timestamp() END, freeze_generation=$1
 WHERE NOT frozen OR freeze_generation=$1`, generation)
	if err != nil {
		return fmt.Errorf("postgres: freeze writers: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: writers are already frozen for generation %q", lockedFreeze)
	}
	return tx.Commit(ctx)
}

// ThawWriters resumes admission, job claims and deletions in the corpus that
// admission and freeze bind to.
func (c *Client) ThawWriters(ctx context.Context) error {
	schema, err := c.writerOperationSchema(ctx, c.Pool)
	if err != nil {
		return fmt.Errorf("postgres: resolve vector writer schema: %w", err)
	}
	state, err := readVectorState(ctx, c.Pool, schema)
	if err != nil || !state.Frozen {
		return err
	}
	fence, err := c.FenceGeneration(ctx, state.FreezeGeneration)
	if err != nil {
		return err
	}
	defer fence.Close(ctx)
	if fence.prefix != schema {
		return errors.New("postgres: vector writer schema changed during thaw")
	}
	if _, err = fence.conn.Exec(ctx, `WITH opened AS (
 UPDATE `+fence.prefix+`vector_state SET frozen=FALSE, frozen_at=NULL, freeze_generation=NULL
 WHERE frozen_at=$1 AND freeze_generation=$2 RETURNING active_generation
) UPDATE `+fence.prefix+`vector_generations SET state=CASE WHEN ever_active THEN 'retired' ELSE 'staging' END,
 corpus_digest=NULL, verification=NULL, verified_at=NULL, updated_at=NOW()
 WHERE state='verified' AND name <> (SELECT active_generation FROM opened)`, state.FrozenAt, state.FreezeGeneration); err != nil {
		return fmt.Errorf("postgres: resume writers: %w", err)
	}
	return nil
}

// WriterQuiesce reports whether the freeze has settled for at least window, no
// job can still be completed and no deletion receipt remains open.
func (c *Client) WriterQuiesce(ctx context.Context, window time.Duration) (Quiesce, error) {
	var status Quiesce
	err := withBoundedTx(ctx, c.Pool.BeginTx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) (err error) {
		status, err = readWriterQuiesce(ctx, tx, c.prefix, window)
		return err
	})
	return status, err
}

// countOpenJobChanges counts the open transactions that have changed the job
// queue. A completion or a renewal that passed its lease check in time can
// commit after the lease and its settling time, and its table lock shows it: a
// statement that changes ingest_jobs takes ROW EXCLUSIVE before it tests the
// lease and keeps it to the end of the transaction, also when that transaction
// is prepared. Readers hold weaker locks and do not count. pg_locks is read
// instead of locking the job rows because the maintenance login can only read
// the table.
//
// The caller reads the jobs afterwards, in a later statement of the same READ
// COMMITTED transaction. A change that ended before this read is then in the
// snapshot of that statement. A change that begins after it comes too late for
// every lease that the statement finds over, because NOW() is the start of the
// transaction. In a single statement the snapshot is older than the lock read,
// and a commit between the two would be in neither.
func countOpenJobChanges(ctx context.Context, tx pgx.Tx, prefix string) (int, error) {
	var open int
	err := tx.QueryRow(ctx, `SELECT count(DISTINCT l.virtualtransaction) FROM pg_catalog.pg_locks l
 WHERE l.locktype='relation' AND l.granted AND l.mode='RowExclusiveLock'
  AND l.database=(SELECT d.oid FROM pg_catalog.pg_database d WHERE d.datname=pg_catalog.current_database())
  AND l.relation='`+strings.ReplaceAll(prefix+"ingest_jobs", "'", "''")+`'::pg_catalog.regclass`).Scan(&open)
	if err != nil {
		return 0, fmt.Errorf("postgres: read open job changes: %w", err)
	}
	return open, nil
}

// writerQuiesceColumns reads running jobs and open deletions from the schema
// prefix names, or through the search path when prefix is empty. Once the
// freeze has settled, a job counts until the settling time after its lease has
// passed; before that, activation is refused anyway.
func writerQuiesceColumns(prefix string) string {
	jobs := prefix + "ingest_jobs"
	return `frozen, COALESCE(frozen_at + make_interval(secs=>$1) <= NOW(), FALSE),
 (SELECT count(*) FROM ` + jobs + ` WHERE state='running' AND (lease_until > NOW()
   OR frozen_at + make_interval(secs=>$1) <= NOW() AND lease_until + make_interval(secs=>$1) > NOW())),
 (SELECT count(*) FROM ` + prefix + `document_deletions WHERE NOT finalized),
 ARRAY(SELECT document_id::text FROM ` + prefix + `document_deletions WHERE NOT finalized ORDER BY document_id LIMIT $2)`
}

// ReadActivationReadiness observes quiescence and the requested generation's verification together.
func (c *Client) ReadActivationReadiness(ctx context.Context, name string, window time.Duration) (ActivationReadiness, error) {
	var result ActivationReadiness
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, fmt.Errorf("postgres: read activation readiness for generation %q: %w", name, err)
	}
	defer rollbackFencedWriterTx(ctx, tx)
	open, err := countOpenJobChanges(ctx, tx, c.prefix)
	if err != nil {
		return result, err
	}
	row := tx.QueryRow(ctx, `SELECT active_generation, COALESCE(freeze_generation, ''), frozen_at,
 target.state, target.pending_write, COALESCE(target.corpus_digest, ''), `+writerQuiesceColumns(c.prefix)+`
 FROM `+c.prefix+`vector_state CROSS JOIN vector_generations AS target WHERE target.name=$3`, window.Seconds(), maxReportedOpenDeletions, name)
	if err := scanWriterQuiesce(row, open, &result.Quiesce, &result.Active, &result.FreezeGeneration, &result.FrozenAt,
		&result.TargetState, &result.PendingWrite, &result.CorpusDigest); err != nil {
		return ActivationReadiness{}, fmt.Errorf("postgres: read activation readiness for generation %q: %w", name, err)
	}
	return result, nil
}

func readWriterQuiesce(ctx context.Context, tx pgx.Tx, prefix string, window time.Duration) (Quiesce, error) {
	var status Quiesce
	open, err := countOpenJobChanges(ctx, tx, prefix)
	if err != nil {
		return status, err
	}
	row := tx.QueryRow(ctx, `SELECT `+writerQuiesceColumns(prefix)+` FROM `+prefix+`vector_state`, window.Seconds(), maxReportedOpenDeletions)
	if err := scanWriterQuiesce(row, open, &status); err != nil {
		return status, fmt.Errorf("postgres: read writer state: %w", err)
	}
	return status, nil
}

func scanWriterQuiesce(row pgx.Row, openChanges int, status *Quiesce, fields ...any) error {
	if err := row.Scan(append(fields, &status.Frozen, &status.Settled, &status.RunningJobs, &status.OpenDeletions, &status.OpenDeletionIDs)...); err != nil {
		return err
	}
	status.UncommittedJobs = openChanges
	status.RunningJobs = max(status.RunningJobs, openChanges)
	if len(status.OpenDeletionIDs) == 0 {
		status.OpenDeletionIDs = nil
	}
	return nil
}

func frozenFor(state VectorState, generation string) error {
	switch {
	case !state.Frozen:
		return fmt.Errorf("postgres: writers are not frozen for generation %q", generation)
	case state.FreezeGeneration != generation:
		return fmt.Errorf("postgres: writers are frozen for generation %q, not %q", state.FreezeGeneration, generation)
	}
	return nil
}

// RecordVerification stores a passing verification of a generation under the freeze. It
// may return ErrGenerationCommitUnconfirmed if the commit outcome cannot be confirmed.
func (c *Client) RecordVerification(ctx context.Context, generation, corpusDigest string, report json.RawMessage) error {
	fence, err := c.FenceGeneration(ctx, generation)
	if err != nil {
		return err
	}
	defer fence.Close(ctx)
	return fence.RecordVerification(ctx, time.Time{}, corpusDigest, report)
}

// commitVerificationStep commits tx. A commit error that cannot prove the
// transaction was not applied is marked ErrGenerationCommitUnconfirmed.
func commitVerificationStep(ctx context.Context, tx pgx.Tx) error {
	err := tx.Commit(ctx)
	if sqlMutationUnconfirmed(err) {
		return fmt.Errorf("%w: %w", ErrGenerationCommitUnconfirmed, err)
	}
	return err
}

// BeginVerification revokes any approval before checking the target again.
// A commit whose outcome is unknown returns ErrGenerationCommitUnconfirmed; the approval may then already be revoked.
func (f *GenerationFence) BeginVerification(ctx context.Context) (time.Time, error) {
	defer endLostSession(f.conn)
	tx, err := beginSession(ctx, f.conn, pgx.TxOptions{})
	if err != nil {
		return time.Time{}, err
	}
	defer f.rollbackFenceTx(ctx, tx)
	state, err := lockVectorState(ctx, tx, f.prefix)
	if err != nil {
		return time.Time{}, err
	}
	if freezeErr := frozenFor(state, f.name); freezeErr != nil {
		return time.Time{}, freezeErr
	}
	tag, err := tx.Exec(ctx, `UPDATE `+f.prefix+`vector_generations
 SET state=CASE WHEN ever_active THEN 'retired' ELSE 'staging' END,
 corpus_digest=NULL, verification=NULL, verified_at=NULL, updated_at=NOW()
 WHERE name=$1 AND state <> 'active'`, f.name)
	if err != nil {
		return time.Time{}, fmt.Errorf("postgres: invalidate verification: %w", err)
	}
	if tag.RowsAffected() != 1 || state.FrozenAt == nil {
		return time.Time{}, fmt.Errorf("postgres: cannot begin verification of generation %q", f.name)
	}
	if err := commitVerificationStep(ctx, tx); err != nil {
		return time.Time{}, err
	}
	return *state.FrozenAt, nil
}

// RecordVerification approves this target only under the same writer freeze.
// A commit whose outcome is unknown returns ErrGenerationCommitUnconfirmed; the approval may then already be recorded.
func (f *GenerationFence) RecordVerification(ctx context.Context, frozenAt time.Time, corpusDigest string, report json.RawMessage) error {
	defer endLostSession(f.conn)
	if corpusDigest == "" {
		return errors.New("postgres: a verification needs a corpus digest")
	}
	tx, err := beginSession(ctx, f.conn, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer f.rollbackFenceTx(ctx, tx)
	state, err := lockVectorState(ctx, tx, f.prefix)
	if err != nil {
		return err
	}
	if freezeErr := frozenFor(state, f.name); freezeErr != nil {
		return freezeErr
	}
	if !frozenAt.IsZero() && (state.FrozenAt == nil || !state.FrozenAt.Equal(frozenAt)) {
		return errors.New("postgres: writers were thawed during verification")
	}
	tag, err := tx.Exec(ctx, `UPDATE `+f.prefix+`vector_generations SET state='verified', corpus_digest=$2, verification=$3, verified_at=NOW(), updated_at=NOW()
 WHERE name=$1 AND state IN ('staging','verified','retired') AND NOT pending_write`, f.name, corpusDigest, []byte(report))
	if err != nil {
		return fmt.Errorf("postgres: record verification: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: generation %q is missing, already active or has an unconfirmed target write", f.name)
	}
	return commitVerificationStep(ctx, tx)
}

// requireServiceableFixtures refuses to move serving to a generation that binds
// a different physical store than an active evaluation fixture. The fixture's
// jobs and its receipt-qualified deletion belong to workers attached to the
// bound store, and the replicas of the previous generation are fenced after the
// switch. An unknown legacy binding matches no store. Deleting a fixture by its
// original receipt retires the reservation, so it no longer blocks the switch.
// A generation that is unregistered or already active changes nothing. active
// is the generation recorded in the vector state the caller locks or publishes
// to, so a vector_state elsewhere on the search path cannot skip the check.
// prefix names the schema of that vector state, and the target and the
// fixtures are read from the same schema.
func requireServiceableFixtures(ctx context.Context, q queryRower, prefix, active, generation string) error {
	if active == generation {
		return nil
	}
	target, err := readGeneration(ctx, q, prefix, generation, "")
	if err != nil || target == nil {
		return err
	}
	var stranded int
	err = q.QueryRow(ctx, `SELECT count(*) FROM `+prefix+`evaluation_fixtures WHERE active_document_id IS NOT NULL AND vector_identity IS DISTINCT FROM $1`,
		domain.FixtureVectorIdentity(target.Store, target.Target, target.Host)).Scan(&stranded)
	if err != nil {
		return fmt.Errorf("postgres: read evaluation fixture bindings: %w", err)
	}
	if stranded > 0 {
		return fmt.Errorf("%w: %d active fixtures would lose their receipts on generation %q; thaw writers if they are frozen, delete each fixture by its original receipt and retry", ErrFixtureReceipts, stranded, generation)
	}
	return nil
}

func lockVectorState(ctx context.Context, tx pgx.Tx, prefix string) (VectorState, error) {
	var s VectorState
	err := scanVectorState(tx.QueryRow(ctx, `SELECT `+vectorStateColumns+` FROM `+prefix+`vector_state FOR UPDATE`), &s)
	if err != nil {
		return s, fmt.Errorf("postgres: lock vector state: %w", err)
	}
	return s, nil
}

// ActivateGeneration makes a verified generation the one replicas must serve.
// It requires the freeze for that generation, a settled and idle system, and a
// corpus unchanged since verification. The caller computes corpusDigest after a
// quiet ReadActivationReadiness, because no job can be completed from then on.
// Writers stay frozen until ThawWriters.
func (c *Client) ActivateGeneration(ctx context.Context, name, corpusDigest string, window time.Duration) error {
	fence, err := c.FenceGeneration(ctx, name)
	if err != nil {
		return err
	}
	defer fence.Close(ctx)
	return fence.Activate(ctx, corpusDigest, window)
}

// Activate makes the fenced target active.
func (f *GenerationFence) Activate(ctx context.Context, corpusDigest string, window time.Duration) error {
	defer endLostSession(f.conn)
	name := f.name
	tx, err := beginSession(ctx, f.conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer f.rollbackFenceTx(ctx, tx)
	state, err := lockVectorState(ctx, tx, f.prefix)
	if err != nil {
		return err
	}
	target, err := readGeneration(ctx, tx, f.prefix, name, "FOR UPDATE")
	if err != nil {
		return err
	}
	if target == nil {
		return fmt.Errorf("postgres: generation %q is not registered", name)
	}
	if state.Active == name {
		return fmt.Errorf("postgres: generation %q is already active", name)
	}
	if freezeErr := frozenFor(state, name); freezeErr != nil {
		return freezeErr
	}
	if fixtureErr := requireServiceableFixtures(ctx, tx, f.prefix, state.Active, name); fixtureErr != nil {
		return fixtureErr
	}
	quiesce, err := readWriterQuiesce(ctx, tx, f.prefix, window)
	if err != nil {
		return err
	}
	if !quiesce.Quiet() {
		return &ActivationQuiesceError{Quiesce: quiesce, Window: window}
	}
	if target.State != StateVerified || target.PendingWrite {
		return fmt.Errorf("postgres: generation %q is %s; it must be verified", name, target.State)
	}
	if target.CorpusDigest != corpusDigest {
		return fmt.Errorf("postgres: corpus changed since verification of generation %q", name)
	}
	if _, err = tx.Exec(ctx, `UPDATE `+f.prefix+`vector_generations SET state='retired', updated_at=NOW() WHERE name=$1 AND state='active'`, state.Active); err != nil {
		return fmt.Errorf("postgres: retire generation %q: %w", state.Active, err)
	}
	if _, err = tx.Exec(ctx, `UPDATE `+f.prefix+`vector_generations SET state='active', ever_active=TRUE, updated_at=NOW() WHERE name=$1`, name); err != nil {
		return fmt.Errorf("postgres: activate generation %q: %w", name, err)
	}
	if _, err = tx.Exec(ctx, `UPDATE `+f.prefix+`vector_state SET active_generation=$1, active_profile_hash=$2`, name, target.Profile.Hash()); err != nil {
		return fmt.Errorf("postgres: record active generation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		// The COMMIT outcome may be unknown. A lost session is ended by the
		// deferred discard; the caller checks the active generation.
		return err
	}
	return nil
}

// guardGenerationWrite locks the generation row and refuses live or missing targets.
// A write invalidates any earlier verification.
func guardGenerationWrite(ctx context.Context, tx pgx.Tx, prefix, generation string) error {
	state, err := readVectorState(ctx, tx, prefix)
	if err != nil {
		return err
	}
	if state.Active == generation {
		return fmt.Errorf("%w: %q", ErrLiveTarget, generation)
	}
	tag, err := tx.Exec(ctx, `UPDATE `+prefix+`vector_generations SET state='staging', corpus_digest=NULL, verification=NULL, verified_at=NULL, updated_at=NOW()
 WHERE name=$1 AND state IN ('staging','verified','retired') AND NOT pending_write`, generation)
	if err != nil {
		return fmt.Errorf("postgres: mark generation %q staging: %w", generation, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: generation %q is missing or has an unconfirmed target write", generation)
	}
	return nil
}

// GenerationCheckpoints returns the ledger entries for the supplied documents.
func (l GenerationLedger) GenerationCheckpoints(ctx context.Context, generation string, documentIDs []string) (map[string]Checkpoint, error) {
	defer endLostSession(l.session)
	out := make(map[string]Checkpoint, len(documentIDs))
	if len(documentIDs) == 0 {
		return out, nil
	}
	rows, err := l.db.Query(ctx, `SELECT document_id::text, source_revision, COALESCE(incarnation::text, ''), chunk_ids, complete, copied, embedded
 FROM vector_generation_documents WHERE generation=$1 AND document_id=ANY($2::uuid[])`, generation, documentIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres: read generation checkpoints: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cp Checkpoint
		if err = rows.Scan(&cp.DocumentID, &cp.SourceRevision, &cp.Incarnation, &cp.ChunkIDs, &cp.Complete, &cp.Copied, &cp.Embedded); err != nil {
			return nil, fmt.Errorf("postgres: read generation checkpoint: %w", err)
		}
		out[cp.DocumentID] = cp
	}
	return out, rows.Err()
}

// BeginGenerationDocument records the intent to write keys for a document and
// returns every key the ledger now holds for it. The recorded set only grows
// until completion, so an interrupted write never strands a key the ledger
// cannot find.
func (l GenerationLedger) BeginGenerationDocument(ctx context.Context, generation, documentID string, chunkIDs []string) ([]string, error) {
	defer endLostSession(l.session)
	tx, err := beginSession(ctx, l.db, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if guardErr := guardGenerationWrite(ctx, tx, l.prefix, generation); guardErr != nil {
		return nil, guardErr
	}
	var existing []string
	err = tx.QueryRow(ctx, `SELECT chunk_ids FROM vector_generation_documents WHERE generation=$1 AND document_id=$2 FOR UPDATE`, generation, documentID).Scan(&existing)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("postgres: read generation ledger: %w", err)
	}
	union := slices.Clone(existing)
	union = append(union, chunkIDs...)
	slices.Sort(union)
	union = slices.Compact(union)
	if _, err = tx.Exec(ctx, `INSERT INTO vector_generation_documents(generation, document_id, source_revision, chunk_ids, complete)
 VALUES($1,$2,'',$3,FALSE)
 ON CONFLICT (generation, document_id) DO UPDATE SET source_revision='', incarnation=NULL, chunk_ids=EXCLUDED.chunk_ids, complete=FALSE, copied=0, embedded=0, checkpointed_at=NOW()`, generation, documentID, union); err != nil {
		return nil, fmt.Errorf("postgres: record generation intent: %w", err)
	}
	return union, tx.Commit(ctx)
}

// CompleteGenerationDocument marks a document's target keys current for a source revision.
func (l GenerationLedger) CompleteGenerationDocument(ctx context.Context, generation, documentID, revision, incarnation string, chunkIDs []string, copied, embedded int) error {
	defer endLostSession(l.session)
	if revision == "" || incarnation == "" {
		return errors.New("postgres: a checkpoint needs a source revision and incarnation")
	}
	tx, err := beginSession(ctx, l.db, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if guardErr := guardGenerationWrite(ctx, tx, l.prefix, generation); guardErr != nil {
		return guardErr
	}
	ids := slices.Clone(chunkIDs)
	slices.Sort(ids)
	tag, err := tx.Exec(ctx, `UPDATE vector_generation_documents SET source_revision=$3, incarnation=$4::uuid, chunk_ids=$5, complete=TRUE, copied=$6, embedded=$7, checkpointed_at=NOW()
 WHERE generation=$1 AND document_id=$2`, generation, documentID, revision, incarnation, ids, copied, embedded)
	if err != nil {
		return fmt.Errorf("postgres: complete generation checkpoint: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: no write intent recorded for document %s", documentID)
	}
	return tx.Commit(ctx)
}

// ReopenGenerationDocuments makes staging write the supplied documents again
// and returns how many checkpoints were complete before. The recorded keys stay,
// so a key that is no longer current is still removed.
func (l GenerationLedger) ReopenGenerationDocuments(ctx context.Context, generation string, documentIDs []string) (int, error) {
	defer endLostSession(l.session)
	tag, err := l.db.Exec(ctx, `UPDATE vector_generation_documents SET source_revision='', incarnation=NULL, complete=FALSE, copied=0, embedded=0, checkpointed_at=NOW()
 WHERE generation=$1 AND document_id=ANY($2::uuid[]) AND complete`, generation, documentIDs)
	if err != nil {
		return 0, fmt.Errorf("postgres: open generation checkpoints again: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// CountGenerationDocuments counts ledger entries by completion.
func (c *Client) CountGenerationDocuments(ctx context.Context, generation string) (complete, incomplete int, err error) {
	err = c.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE complete), count(*) FILTER (WHERE NOT complete)
 FROM vector_generation_documents WHERE generation=$1`, generation).Scan(&complete, &incomplete)
	if err != nil {
		return 0, 0, fmt.Errorf("postgres: count generation documents: %w", err)
	}
	return complete, incomplete, nil
}

// OrphanedGenerationDocuments lists ledger entries whose document is no longer
// an eligible completed document in the source, so their target keys must be removed.
func (l GenerationLedger) OrphanedGenerationDocuments(ctx context.Context, generation string, limit int) ([]Checkpoint, error) {
	defer endLostSession(l.session)
	rows, err := l.db.Query(ctx, `SELECT l.document_id::text, l.source_revision, COALESCE(l.incarnation::text, ''), l.chunk_ids, l.complete, l.copied, l.embedded
 `+orphanedLedger+` ORDER BY l.document_id LIMIT $2`, generation, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list orphaned generation documents: %w", err)
	}
	defer rows.Close()
	var out []Checkpoint
	for rows.Next() {
		var cp Checkpoint
		if err = rows.Scan(&cp.DocumentID, &cp.SourceRevision, &cp.Incarnation, &cp.ChunkIDs, &cp.Complete, &cp.Copied, &cp.Embedded); err != nil {
			return nil, fmt.Errorf("postgres: read orphaned generation document: %w", err)
		}
		out = append(out, cp)
	}
	return out, rows.Err()
}

const orphanedLedger = `FROM vector_generation_documents l
 WHERE l.generation=$1 AND NOT EXISTS (SELECT 1 FROM documents d WHERE d.id=l.document_id AND ` + eligibleDocument + `)`

// HasOrphanedGenerationDocuments checks for remaining cleanup without loading keys.
func (l GenerationLedger) HasOrphanedGenerationDocuments(ctx context.Context, generation string) (bool, error) {
	defer endLostSession(l.session)
	var found bool
	err := l.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 `+orphanedLedger+`)`, generation).Scan(&found)
	return found, err
}

// CountOrphanedGenerationDocuments counts every ledger entry whose document is
// no longer an eligible source, without loading its keys.
func (l GenerationLedger) CountOrphanedGenerationDocuments(ctx context.Context, generation string) (int, error) {
	defer endLostSession(l.session)
	var n int
	if err := l.db.QueryRow(ctx, `SELECT count(*) `+orphanedLedger, generation).Scan(&n); err != nil {
		return 0, fmt.Errorf("postgres: count orphaned generation documents: %w", err)
	}
	return n, nil
}

// CountMissingGenerationDocuments counts the eligible documents that have no
// complete checkpoint of their present incarnation in the generation. It is one
// anti-join of the document key against the ledger key, so it reads no chunk and
// no text and returns one number. A checkpoint whose source revision differs
// while the incarnation is the same is not found here: only the revision query
// of staging and verification can tell.
func (l GenerationLedger) CountMissingGenerationDocuments(ctx context.Context, generation string) (int, error) {
	defer endLostSession(l.session)
	var n int
	err := l.db.QueryRow(ctx, `SELECT count(*) FROM documents d WHERE `+eligibleDocument+`
 AND NOT EXISTS (SELECT 1 FROM vector_generation_documents l
  WHERE l.generation=$1 AND l.document_id=d.id AND l.complete AND l.incarnation=COALESCE(d.incarnation, d.id))`, generation).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("postgres: count generation documents without a checkpoint: %w", err)
	}
	return n, nil
}

// ForgetGenerationDocument removes a ledger entry after its target keys are gone.
func (l GenerationLedger) ForgetGenerationDocument(ctx context.Context, generation, documentID string) error {
	defer endLostSession(l.session)
	tx, err := beginSession(ctx, l.db, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if guardErr := guardGenerationWrite(ctx, tx, l.prefix, generation); guardErr != nil {
		return guardErr
	}
	if _, err = tx.Exec(ctx, `DELETE FROM vector_generation_documents WHERE generation=$1 AND document_id=$2`, generation, documentID); err != nil {
		return fmt.Errorf("postgres: forget generation document: %w", err)
	}
	return tx.Commit(ctx)
}
