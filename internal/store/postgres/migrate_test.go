package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"log/slog"
	neturl "net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedMigrationsIncludeIndexVisibilityAndMixedPDF(t *testing.T) {
	migrations, err := loadMigrations(migrationFiles)
	require.NoError(t, err)
	names := make(map[int]string, len(migrations))
	for _, migration := range migrations {
		names[migration.version] = migration.name
	}
	require.Equal(t, "012_index_visibility.sql", names[12])
	require.Equal(t, "015_mixed_pdf_ocr.sql", names[15])
}

func TestVectorGenerationMigrationSharesPublishedInventory(t *testing.T) {
	migrations, err := loadMigrations(migrationFiles)
	require.NoError(t, err)
	names := make(map[int]string, len(migrations))
	for _, m := range migrations {
		names[m.version] = m.name
	}
	require.Equal(t, "012_index_visibility.sql", names[12])
	require.Equal(t, "016_vector_generations.sql", names[16])
}

func TestVectorGenerationMigrationUpgradesPublishedVisibilitySchema(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, c, 12)
	ctx := t.Context()
	id := uuid.NewString()
	leaseToken := uuid.NewString()
	observedAt := time.Now().UTC().Truncate(time.Second)
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,content,index_visibility,index_visibility_observed_at)
		VALUES($1,'preserved source','sample_seen',$2)`, id, observedAt)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO ingest_jobs(document_id,lease_token) VALUES($1,$2)`, id, leaseToken)
	require.NoError(t, err)

	var checksum string
	var appliedAt time.Time
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT checksum,applied_at FROM schema_migrations WHERE version=12`).Scan(&checksum, &appliedAt))
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	var preserved bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT checksum=$1 AND applied_at=$2 FROM schema_migrations WHERE version=12`, checksum, appliedAt).Scan(&preserved))
	require.True(t, preserved)
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT d.index_visibility='sample_seen' AND d.index_visibility_observed_at=$2 AND j.lease_token=$3
		FROM documents d JOIN ingest_jobs j ON j.document_id=d.id WHERE d.id=$1`, id, observedAt, leaseToken).Scan(&preserved))
	require.True(t, preserved)
	state, err := c.VectorState(ctx)
	require.NoError(t, err)
	require.Equal(t, LegacyGeneration, state.Active)
	require.Empty(t, state.LegacyStore)
	require.False(t, state.Frozen)
}

func TestDeletionMigrationPreservesLiveStorageAndLease(t *testing.T) {
	url := startTestDatabase(t)
	c := migrationTestClient(t, url)
	applyMigrationPrefix(t, c, 9)
	ctx := t.Context()
	req := jobsRequest("preserved source content")
	key := "objects/preserved.txt"
	req.Document.S3Key = &key
	id := req.Document.ID
	// Seed the SQL shape used by an executable before the additive migrations.
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,content,s3_key,fingerprint) VALUES($1,$2,$3,$4)`,
		id, req.Document.Content, key, req.Fingerprint)
	require.NoError(t, err)
	require.NoError(t, c.StoreFingerprint(ctx, req.Fingerprint, string(id)))
	_, err = c.Pool.Exec(ctx, `INSERT INTO ingest_jobs(document_id,state,attempts,lease_owner,lease_until)
		VALUES($1,'running',1,'schema-upgrade',clock_timestamp()+interval '1 minute')`, id)
	require.NoError(t, err)
	chunkID := uuid.NewString()
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'preserved chunk',2)`, chunkID, id)
	require.NoError(t, err)

	type snapshot struct {
		filenode uint32
		rows     map[string]map[string]json.RawMessage
	}
	read := func() snapshot {
		var s snapshot
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pg_relation_filenode('documents'), jsonb_build_object(
			'documents', to_jsonb(d), 'chunks', to_jsonb(ch),
			'document_fingerprints', to_jsonb(f), 'ingest_jobs', to_jsonb(j))
			FROM documents d JOIN chunks ch ON ch.document_id=d.id
			JOIN document_fingerprints f ON f.document_id=d.id JOIN ingest_jobs j ON j.document_id=d.id
			WHERE d.id=$1 AND j.state='running' AND j.lease_until > clock_timestamp()`, id).Scan(&s.filenode, &s.rows))
		return s
	}
	before := read()
	require.NoError(t, c.RunMigrations(ctx))
	after := read()
	require.Equal(t, before.filenode, after.filenode)
	// Additive migrations may add columns. Every original column must keep its value.
	for table, row := range before.rows {
		require.Subset(t, after.rows[table], row, "preserve the original %s row", table)
	}
	var layoutAttempt *int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT layout_claim_attempt FROM ingest_jobs WHERE document_id=$1`, id).Scan(&layoutAttempt))
	require.Nil(t, layoutAttempt)
	requireRecordedMigrations(t, c)
	requireInactiveDeletionSchema(t, c)

	restarted := migrationTestClient(t, url)
	require.NoError(t, restarted.RunMigrations(ctx))
	var stored *string
	require.NoError(t, restarted.Pool.QueryRow(ctx, `SELECT incarnation::text FROM documents WHERE id=$1`, id).Scan(&stored))
	require.Nil(t, stored)
	requireHistoricalIncarnation(t, restarted.WithDocumentIncarnations(), string(id))
	summary, err := restarted.GetDocumentSummary(ctx, id)
	require.NoError(t, err)
	require.Equal(t, domain.VisibilityUnknown, summary.IndexVisibility)
	require.Nil(t, summary.IndexVisibilityObservedAt)

	// The old worker's heartbeat still works with the vector mutation migration in place.
	tag, err := restarted.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=now()+interval '1 minute'
		WHERE document_id=$1 AND lease_owner='schema-upgrade' AND attempts=1 AND state='running' AND lease_until>now()`, id)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	// The upgraded worker can reclaim the original job after its old lease expires.
	_, err = restarted.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp() WHERE document_id=$1`, id)
	require.NoError(t, err)
	job, err := restarted.ClaimJob(ctx, "schema-upgrade", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, string(id), job.Incarnation)
	require.False(t, job.ScopedVectors)
	require.Equal(t, 2, job.Attempts)

	completed, err := restarted.CompleteJob(ctx, *job, []domain.Chunk{{ID: domain.ChunkID(chunkID), Text: "preserved chunk", TokenCount: 2}}, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, completed)
	effective := string(id)
	for range 2 {
		require.NoError(t, restarted.DeleteDocument(ctx, id))
		result, err := restarted.AcceptDocument(ctx, req)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, result.Outcome)
		var next string
		require.NoError(t, restarted.Pool.QueryRow(ctx, `SELECT incarnation::text FROM documents WHERE id=$1`, id).Scan(&next))
		_, err = uuid.Parse(next)
		require.NoError(t, err)
		require.NotEqual(t, effective, next)
		require.NotEqual(t, string(id), next)
		effective = next
	}
	requireInactiveDeletionSchema(t, restarted)
}

func requireHistoricalIncarnation(t *testing.T, lister domain.DocumentLister, id string) {
	t.Helper()
	t.Run("status", func(t *testing.T) {
		doc, err := lister.GetDocumentSummary(t.Context(), domain.DocumentID(id))
		require.NoError(t, err)
		require.NotNil(t, doc)
		require.Equal(t, id, doc.Incarnation)
	})
	t.Run("stream", func(t *testing.T) {
		var incarnations []string
		require.NoError(t, lister.StreamDocuments(t.Context(), func(doc domain.DocumentSummary) error {
			incarnations = append(incarnations, doc.Incarnation)
			return nil
		}))
		require.Equal(t, []string{id}, incarnations)
	})
	t.Run("page", func(t *testing.T) {
		docs, err := lister.ListDocumentsPage(t.Context(), "", 1)
		require.NoError(t, err)
		require.Len(t, docs, 1)
		require.Equal(t, id, docs[0].Incarnation)
	})
}

func TestDeletionMigrationRetriesAfterLockTimeout(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, c, 9)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `LOCK TABLE documents IN ACCESS SHARE MODE`)
	require.NoError(t, err)
	start := time.Now()
	err = c.RunMigrations(ctx)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code)
	require.Less(t, time.Since(start), 20*time.Second)
	var columns, tables, history int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM information_schema.columns WHERE table_name='documents' AND column_name='incarnation'),
		(SELECT count(*) FROM information_schema.tables WHERE table_name IN ('document_deletions','document_deletion_activation')),
		(SELECT count(*) FROM schema_migrations)`).Scan(&columns, &tables, &history))
	require.Zero(t, columns)
	require.Zero(t, tables)
	require.Equal(t, 9, history)
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	requireInactiveDeletionSchema(t, c)
}

func TestAccessViewMigrationKeepsRowsAndPrivileges(t *testing.T) {
	ctx := t.Context()
	owner := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, owner, 51)
	serving, _ := publishedServingClientContext(ctx, t, owner)
	seedAccessCatalog(ctx, t, owner, 11)
	rows := readAccessRelations(ctx, t, owner, serving)
	catalog := accessViewCatalog(ctx, t, owner)
	require.NoError(t, owner.RunMigrations(ctx))
	requireRecordedMigrations(t, owner)
	require.Equal(t, rows, readAccessRelations(ctx, t, owner, serving))
	require.Equal(t, catalog, accessViewCatalog(ctx, t, owner))
}

// readAccessRelations reads the relations the serving login may read through
// that login, and the access relation, which it may not read, as the owner.
func readAccessRelations(ctx context.Context, t *testing.T, owner, serving *Client) map[string][]string {
	t.Helper()
	read := func(c *Client, relation string) []string {
		rows, err := c.Pool.Query(ctx, fmt.Sprintf(`SELECT r::text FROM %s r ORDER BY 1`, relation))
		require.NoError(t, err)
		values, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.NotEmpty(t, values, relation)
		return values
	}
	_, err := serving.Pool.Exec(ctx, `SELECT FROM grant_catalog_document_access LIMIT 1`)
	requireSQLState(t, err, "42501")
	return map[string][]string{
		"grant_catalog_document_access":       read(owner, "grant_catalog_document_access"),
		"grant_catalog_readable_documents":    read(serving, "grant_catalog_readable_documents"),
		"grant_catalog_document_set_readable": read(serving, "grant_catalog_document_set_readable"),
	}
}

// accessViewCatalog lists the owner, privileges, options and columns of the
// access relations, and the signature, owner, privileges and execution
// attributes of the set creation function.
func accessViewCatalog(ctx context.Context, t *testing.T, c *Client) []string {
	t.Helper()
	rows, err := c.Pool.Query(ctx, `
SELECT * FROM (
SELECT concat_ws(' ', c.relname, c.relkind, c.relowner::regrole, coalesce(c.relacl::text, '-'), coalesce(c.reloptions::text, '-'),
       string_agg(concat_ws(':', a.attname, format_type(a.atttypid, a.atttypmod), a.attcollation::regcollation), ',' ORDER BY a.attnum))
FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.oid IN ('grant_catalog_document_access'::regclass, 'grant_catalog_readable_documents'::regclass,
    'grant_catalog_document_set_readable'::regclass)
GROUP BY c.oid
UNION ALL
SELECT concat_ws(' ', p.oid::regprocedure, pg_get_function_result(p.oid), p.proowner::regrole, coalesce(p.proacl::text, '-'),
       l.lanname, p.prosecdef, p.provolatile, p.proparallel, p.proleakproof, p.proisstrict, p.prokind,
       coalesce(p.proconfig::text, '-'))
FROM pg_proc p JOIN pg_language l ON l.oid = p.prolang
WHERE p.oid = 'grant_catalog_create_document_set_impl(uuid,uuid,integer,text,uuid[],integer)'::regprocedure
) catalog ORDER BY 1`)
	require.NoError(t, err)
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Len(t, values, 4)
	return values
}

func TestAccessViewMigrationRetriesAfterLockTimeout(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, c, 51)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Any statement reading the relation holds this lock until it ends.
	_, err = tx.Exec(ctx, `LOCK TABLE grant_catalog_document_set_readable IN ACCESS SHARE MODE`)
	require.NoError(t, err)
	start := time.Now()
	err = c.RunMigrations(ctx)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, sqlStateLockNotAvailable, pgErr.Code)
	require.ErrorContains(t, err, "apply migration 052: "+contentionAdvice)
	require.Less(t, time.Since(start), 20*time.Second)
	setReadable := func() string {
		var definition string
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pg_get_viewdef('grant_catalog_document_set_readable'::regclass)`).Scan(&definition))
		return definition
	}
	migrations, err := loadMigrations(testMigrationFiles)
	require.NoError(t, err)
	prefix := slices.IndexFunc(migrations, func(m migration) bool { return m.version > 51 })
	var history, accessHistory int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE version = 52) FROM schema_migrations`).Scan(&history, &accessHistory))
	require.Equal(t, prefix, history)
	require.Zero(t, accessHistory)
	createSet := func() string {
		var source string
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT prosrc FROM pg_proc
WHERE oid = 'grant_catalog_create_document_set_impl(uuid,uuid,integer,text,uuid[],integer)'::regprocedure`).Scan(&source))
		return source
	}
	require.Contains(t, setReadable(), "grant_catalog_readable_documents")
	require.Contains(t, createSet(), "grant_catalog_readable_documents")
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	require.NotContains(t, setReadable(), "grant_catalog_readable_documents")
	require.Contains(t, setReadable(), "grant_catalog_document_grants")
	require.NotContains(t, createSet(), "grant_catalog_readable_documents")
	require.Contains(t, createSet(), "grant_catalog_document_grants")
}

// A statement reading the set relation locks it first and the access relation
// after it. The holder stands for such a statement between those two steps:
// COMMENT locks only the named view. The migration must wait for it without
// holding anything the holder still needs, or one side aborts with 40P01.
func TestAccessViewMigrationReplacesViewsInReaderLockOrder(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, c, 51)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `COMMENT ON VIEW grant_catalog_document_set_readable IS NULL`)
	require.NoError(t, err)

	var migrateErr error
	migrated := make(chan struct{})
	go func() {
		defer close(migrated)
		migrateErr = c.RunMigrations(ctx)
	}()
	// An early failure still ends the holder and waits for the migration, so
	// the database is not torn down under it.
	defer func() {
		_ = tx.Rollback(context.Background())
		cancel()
		<-migrated
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := c.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
			WHERE NOT granted
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND relation = 'grant_catalog_document_set_readable'::regclass)`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 20*time.Millisecond)

	var accessRows int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM grant_catalog_document_access`).Scan(&accessRows))
	require.NoError(t, tx.Rollback(ctx))
	select {
	case <-migrated:
		require.NoError(t, migrateErr)
	case <-ctx.Done():
		t.Fatal("migration did not finish after the holder ended")
	}
	requireRecordedMigrations(t, c)
}

// principalIndexes lists the per-principal grant catalog indexes that exist.
func principalIndexes(ctx context.Context, t *testing.T, c *Client) []string {
	t.Helper()
	rows, err := c.Pool.Query(ctx, `SELECT indexname FROM pg_indexes
WHERE indexname IN ('grant_catalog_document_ownership_principal', 'grant_catalog_document_grants_principal')
ORDER BY indexname`)
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

func TestPrincipalIndexMigrationRetriesAfterLockTimeout(t *testing.T) {
	for _, table := range []string{"grant_catalog_document_ownership", "grant_catalog_document_grants"} {
		t.Run(table, func(t *testing.T) {
			c := migrationTestClient(t, startTestDatabase(t))
			applyMigrationPrefix(t, c, 52)
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			tx, err := c.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.Background()) }()
			// A running catalog write holds this lock until it commits.
			_, err = tx.Exec(ctx, `LOCK TABLE `+table+` IN ROW EXCLUSIVE MODE`)
			require.NoError(t, err)
			start := time.Now()
			err = c.RunMigrations(ctx)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, sqlStateLockNotAvailable, pgErr.Code)
			require.ErrorContains(t, err, "apply migration 053: "+contentionAdvice)
			require.Less(t, time.Since(start), 20*time.Second)
			var indexHistory int
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 53`).Scan(&indexHistory))
			require.Zero(t, indexHistory)
			require.Empty(t, principalIndexes(ctx, t, c), "a failed migration leaves neither index")
			require.NoError(t, tx.Rollback(ctx))
			require.NoError(t, c.RunMigrations(ctx))
			requireRecordedMigrations(t, c)
			require.Equal(t, []string{"grant_catalog_document_grants_principal", "grant_catalog_document_ownership_principal"},
				principalIndexes(ctx, t, c))
		})
	}
}

// A catalog import writes ownership and then grants in one transaction. The
// holder stands for an import that has written ownership: the migration waits
// for it at ownership without having locked grants, so the import can still
// write grants and commit, and the migration then finishes.
func TestPrincipalIndexMigrationLocksInImportOrder(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, c, 52)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `LOCK TABLE grant_catalog_document_ownership IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)

	var migrateErr error
	migrated := make(chan struct{})
	go func() {
		defer close(migrated)
		migrateErr = c.RunMigrations(ctx)
	}()
	defer func() {
		_ = tx.Rollback(context.Background())
		cancel()
		<-migrated
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		lockErr := c.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
			WHERE NOT granted
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND relation = 'grant_catalog_document_ownership'::regclass)`).Scan(&waiting)
		return lockErr == nil && waiting
	}, 10*time.Second, 20*time.Millisecond)

	_, err = tx.Exec(ctx, `LOCK TABLE grant_catalog_document_grants IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err, "the waiting migration holds no lock on grants")
	require.NoError(t, tx.Commit(ctx))
	select {
	case <-migrated:
		require.NoError(t, migrateErr)
	case <-ctx.Done():
		t.Fatal("migration did not finish after the holder ended")
	}
	requireRecordedMigrations(t, c)
	require.Len(t, principalIndexes(ctx, t, c), 2)
}

func TestLegacyPreparationRetriesAfterLockTimeout(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range []struct {
		name    string
		prefix  int
		version int
		column  string
	}{
		{name: "prepare 003", prefix: 2, version: 3, column: "content_preview"},
		{name: "prepare 004", prefix: 3, version: 4, column: "doc_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			c := migrationTestClient(t, startTestDatabase(t))
			applyMigrationPrefix(t, c, tc.prefix)
			ctx := t.Context()
			tx, err := c.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			_, err = tx.Exec(ctx, `LOCK TABLE documents IN ROW EXCLUSIVE MODE`)
			require.NoError(t, err)

			attemptCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			start := time.Now()
			err = c.RunMigrations(attemptCtx)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, sqlStateLockNotAvailable, pgErr.Code)
			require.ErrorContains(t, err, fmt.Sprintf("prepare migration %03d: %s:", tc.version, contentionAdvice))
			require.Less(t, time.Since(start), 20*time.Second)

			var columns, history int
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'documents' AND column_name = $1),
				(SELECT count(*) FROM schema_migrations)`, tc.column).Scan(&columns, &history))
			require.Zero(t, columns)
			require.Equal(t, tc.prefix, history)

			require.NoError(t, tx.Commit(ctx))
			require.NoError(t, c.RunMigrations(ctx))
			requireRecordedMigrations(t, c)
		})
	}
}

func TestDeletionReceiptStorageIsIndependentOfDocument(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	ctx := t.Context()
	require.NoError(t, c.RunMigrations(ctx))
	id, incarnation, owner := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,content) VALUES($1,'source content')`, id)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO document_deletions(document_id,incarnation,kind,source_key,source_bucket,vector_mode,memory_owner,step,held,claim,claim_until)
		VALUES($1,$2,'legacy_reservation','original.txt','stored-files','memory',$3,1,TRUE,$3,now()+interval '1 minute')`, id, incarnation, owner)
	require.NoError(t, err)
	require.NoError(t, c.DeleteDocument(ctx, domain.DocumentID(id)))
	var retained bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT incarnation=$2 AND kind='legacy_reservation' AND source_key='original.txt'
		AND source_bucket='stored-files' AND vector_mode='memory' AND memory_owner=$3 AND step=1
		AND held AND NOT finalized AND claim=$3 AND claim_until>now() FROM document_deletions WHERE document_id=$1`, id, incarnation, owner).Scan(&retained))
	require.True(t, retained)
	for _, kind := range []string{"qualified_intent", "quarantine"} {
		_, err = c.Pool.Exec(ctx, `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,vector_index,vector_namespace)
			VALUES($1,$2,$3,'revision','original-index','original-namespace')`, uuid.NewString(), incarnation, kind)
		require.NoError(t, err)
	}
	_, err = c.Pool.Exec(ctx, `INSERT INTO document_deletion_activation(singleton) VALUES (FALSE)`)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
}

func requireInactiveDeletionSchema(t *testing.T, c *Client) {
	t.Helper()
	var receipts, markers, active int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM document_deletions), count(*), count(activated_at) FROM document_deletion_activation`).Scan(&receipts, &markers, &active))
	require.Zero(t, receipts)
	require.Equal(t, 1, markers)
	require.Zero(t, active)
}

func TestDocumentCollectionsUpgradePreservesIdentity(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, client, 6)
	const content = "Existing default collection content"
	const id = "00000000-0000-4000-8000-000000000005"
	fingerprint := chunker.Fingerprint(content)
	_, err := client.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,fingerprint) VALUES($1,$2,'completed',$3)`, id, content, fingerprint)
	require.NoError(t, err)
	_, err = client.Pool.Exec(t.Context(), `INSERT INTO document_fingerprints(fingerprint,document_id) VALUES($1,$2)`, fingerprint, id)
	require.NoError(t, err)
	const legacyID = "00000000-0000-4000-8000-000000000006"
	_, err = client.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status) VALUES($1,'Legacy content without stored fingerprint','completed')`, legacyID)
	require.NoError(t, err)
	require.NoError(t, client.RunMigrations(t.Context()))
	requireRecordedMigrations(t, client)
	var collection, storedContent, storedFingerprint string
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT collection,content,fingerprint FROM documents WHERE id=$1`, id).Scan(&collection, &storedContent, &storedFingerprint))
	require.Empty(t, collection)
	require.Equal(t, content, storedContent)
	require.Equal(t, fingerprint, storedFingerprint)
	result, err := client.AcceptDocument(t.Context(), jobsRequest(content))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, result.Outcome)
	require.Equal(t, domain.DocumentID(id), result.DocumentID)
	req := jobsRequest("Legacy content without stored fingerprint")
	req.Document.ID = legacyID
	req.CallerSupplied = true
	result, err = client.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, result.Outcome)
	req.Collection = "archive"
	req.Fingerprint = chunker.ScopedFingerprint(req.Collection, req.Document.Content)
	result, err = client.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptConflict, result.Outcome)
	var index string
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT indexdef FROM pg_indexes WHERE tablename='documents' AND indexname='idx_documents_collection_id'`).Scan(&index))
	require.Contains(t, index, "(collection, id)")
	require.NoError(t, client.RunMigrations(t.Context()))
}

func applyMigrationPrefix(t *testing.T, client *Client, through int) {
	t.Helper()
	applyMigrationsWhere(t, client, func(version int) bool { return version <= through })
}

// applyMigrationPrefixForCurrentWriters also applies migration 055. Every server
// migrates before it serves, so the writers of this release always find its columns.
func applyMigrationPrefixForCurrentWriters(t *testing.T, client *Client, through int) {
	t.Helper()
	applyMigrationsWhere(t, client, func(version int) bool { return version <= through || version == 55 })
}

// applyMigrationsExcept applies and records every embedded migration except
// the listed versions, which reproduces a database migrated by a build that
// predates them even when their numbers sit below later migrations.
func applyMigrationsExcept(t *testing.T, client *Client, versions ...int) {
	t.Helper()
	applyMigrationsWhere(t, client, func(version int) bool { return !slices.Contains(versions, version) })
}

func applyMigrationsWhere(t *testing.T, client *Client, include func(version int) bool) {
	t.Helper()
	migrations, err := loadMigrations(testMigrationFiles)
	require.NoError(t, err)
	ctx := t.Context()
	_, err = client.Pool.Exec(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`)
	require.NoError(t, err)
	for _, m := range migrations {
		if !include(m.version) {
			continue
		}
		// Apply each migration the way the runner does, including the column
		// preparation for the migrations whose published probes also see other
		// schemas of the same database.
		tx, err := client.Pool.Begin(ctx)
		require.NoError(t, err)
		require.NoError(t, prepareLegacyMigration(ctx, tx, m.name))
		_, err = tx.Exec(ctx, m.sql)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO schema_migrations(version,name,checksum) VALUES($1,$2,$3)`, m.version, m.name, m.checksum)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
	}
}

//go:embed migrations/*.sql
var testMigrationFiles embed.FS

type migrationCounter struct {
	queries atomic.Int32
}

func (c *migrationCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "CREATE EXTENSION") || strings.HasPrefix(data.SQL, "ALTER TABLE documents") || strings.HasPrefix(data.SQL, "DO $$") {
		c.queries.Add(1)
	}
	return ctx
}

func (*migrationCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func migrationTestClient(t testing.TB, url string, opts ...Option) *Client {
	t.Helper()
	client, err := NewClient(t.Context(), url, opts...)
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	return client
}

func requireRecordedMigrations(t *testing.T, client *Client) {
	t.Helper()
	files, err := testMigrationFiles.ReadDir("migrations")
	require.NoError(t, err)
	var count int
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT count(*) FROM schema_migrations`).Scan(&count))
	require.Len(t, files, count)
	for _, file := range files {
		body, readErr := testMigrationFiles.ReadFile("migrations/" + file.Name())
		require.NoError(t, readErr)
		var name, checksum string
		var appliedAt time.Time
		require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT name, checksum, applied_at FROM schema_migrations WHERE version=$1`, file.Name()[:3]).Scan(&name, &checksum, &appliedAt))
		require.Equal(t, file.Name(), name)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(body)), checksum)
		require.False(t, appliedAt.IsZero())
	}
}

func TestMigrationsAreAppliedOnce(t *testing.T) {
	url := startTestDatabase(t)
	counter := &migrationCounter{}
	config, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	client := &Client{Pool: &Pool{Pool: pool}}
	require.NoError(t, client.RunMigrations(t.Context()))
	first := counter.queries.Load()
	require.Positive(t, first)
	require.NoError(t, client.RunMigrations(t.Context()))
	require.Equal(t, first, counter.queries.Load(), "restart re-executed migration SQL")
	requireRecordedMigrations(t, client)
}

func TestNewerSchemaIsReportedOnce(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	const message = "database schema is newer than this server"
	require.NoError(t, client.RunMigrations(t.Context()))
	require.NotContains(t, logs.String(), message, "a database that this release migrated is not newer")

	migrations, err := loadMigrations(migrationFiles)
	require.NoError(t, err)
	newest := migrations[len(migrations)-1].version
	for _, version := range []int{newest + 1, newest + 7} {
		_, err = client.Pool.Exec(t.Context(), `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, 'future.sql', 'x')`, version)
		require.NoError(t, err)
	}
	logs.Reset()
	require.NoError(t, client.RunMigrations(t.Context()))
	var warnings []map[string]any
	for line := range strings.SplitSeq(logs.String(), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && strings.HasPrefix(fmt.Sprint(record["msg"]), message) {
			warnings = append(warnings, record)
		}
	}
	require.Len(t, warnings, 1)
	require.Equal(t, "WARN", warnings[0]["level"])
	require.EqualValues(t, newest+7, warnings[0]["newest_applied_migration"])
	require.EqualValues(t, newest, warnings[0]["newest_known_migration"])
}

func TestConcurrentMigrationsSucceed(t *testing.T) {
	url := startTestDatabase(t)
	clients := make([]*Client, 6)
	for i := range clients {
		clients[i] = migrationTestClient(t, url)
	}
	start := make(chan struct{})
	errors := make(chan error, len(clients))
	var group sync.WaitGroup
	ctx := t.Context()
	for _, client := range clients {
		group.Go(func() {
			<-start
			errors <- client.RunMigrations(ctx)
		})
	}
	close(start)
	group.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	requireRecordedMigrations(t, clients[0])
}

func TestLegacySchemaIsAdopted(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	files, err := testMigrationFiles.ReadDir("migrations")
	require.NoError(t, err)
	for _, file := range files {
		if file.Name()[:3] > "005" {
			continue
		}
		body, readErr := testMigrationFiles.ReadFile("migrations/" + file.Name())
		require.NoError(t, readErr)
		_, err = client.Pool.Exec(t.Context(), string(body))
		require.NoError(t, err)
	}
	var id string
	require.NoError(t, client.Pool.QueryRow(t.Context(), `INSERT INTO documents(content, metadata) VALUES ('preserved text', '{"doc_type":"reference"}') RETURNING id::text`).Scan(&id))
	require.NoError(t, client.RunMigrations(t.Context()))
	var content, docType string
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT content, doc_type FROM documents WHERE id=$1`, id).Scan(&content, &docType))
	require.Equal(t, "preserved text", content)
	require.Equal(t, "document", docType)
	requireRecordedMigrations(t, client)
}

func TestSteadyStateStartupTakesNoTableLock(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, client.RunMigrations(t.Context()))
	tx, err := client.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(context.Background())) }()
	_, err = tx.Exec(t.Context(), `LOCK TABLE documents IN ACCESS SHARE MODE`)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.RunMigrations(ctx))
}

func TestModifiedMigrationIsRejected(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, client.RunMigrations(t.Context()))
	_, err := client.Pool.Exec(t.Context(), `UPDATE schema_migrations SET checksum='changed' WHERE version=1`)
	require.NoError(t, err)
	err = client.RunMigrations(t.Context())
	require.ErrorContains(t, err, "migration 001 was modified after it was applied")
}

const migrationWaiterOptions = "statement_timeout=20&lock_timeout=20"

func TestMigrationsWaitForAdvisoryLock(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	tx, err := client.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, migrationLockID)
	require.NoError(t, err)
	waiter := migrationTestClient(t, withFixtureOptions(t, client.Pool.Config().ConnString(), migrationWaiterOptions))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waiter.RunMigrations(ctx) }()
	waitForAdvisoryKey(ctx, t, client, migrationLockID)
	require.NoError(t, tx.Rollback(t.Context()))
	require.NoError(t, <-done)
	conn, err := waiter.Pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	var statementTimeout, lockTimeout string
	require.NoError(t, conn.QueryRow(t.Context(), `SHOW statement_timeout`).Scan(&statementTimeout))
	require.NoError(t, conn.QueryRow(t.Context(), `SHOW lock_timeout`).Scan(&lockTimeout))
	require.Equal(t, "20ms", statementTimeout)
	require.Equal(t, "20ms", lockTimeout)
}

func withFixtureOptions(t testing.TB, address, options string) string {
	t.Helper()
	dsn, err := neturl.Parse(address)
	require.NoError(t, err)
	// pgx applies the last value for a key and reads a literal + as data.
	// Append the encoded options to preserve the original query bytes.
	if dsn.RawQuery != "" && !strings.HasSuffix(dsn.RawQuery, "&") {
		dsn.RawQuery += "&"
	}
	dsn.RawQuery += options
	return dsn.String()
}

func TestWithFixtureOptionsKeepsConnectionOptions(t *testing.T) {
	const address = "postgres://cluster_admin@127.0.0.1/owned?password=fixture%20secret&options=-c%20search_path%3Dpublic&statement_timeout=100&lock_timeout=100&client_encoding=LATIN1"
	before, err := pgx.ParseConfig(address)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		options string
		want    map[string]string
	}{
		{"migration waiter", migrationWaiterOptions, map[string]string{"statement_timeout": "20", "lock_timeout": "20"}},
		{"LATIN1 client", utf8ClientOptions, map[string]string{"client_encoding": "UTF8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after, err := pgx.ParseConfig(withFixtureOptions(t, address, tc.options))
			require.NoError(t, err)
			require.Equal(t, before.Password, after.Password)
			require.Equal(t, before.RuntimeParams["options"], after.RuntimeParams["options"])
			for key, want := range tc.want {
				require.Equal(t, want, after.RuntimeParams[key], key)
			}
		})
	}
	t.Run("empty query", func(t *testing.T) {
		after, err := pgx.ParseConfig(withFixtureOptions(t, "postgres://cluster_admin@127.0.0.1/owned", utf8ClientOptions))
		require.NoError(t, err)
		require.Equal(t, "UTF8", after.RuntimeParams["client_encoding"])
	})
}

func TestFailedMigrationRollsBack(t *testing.T) {
	client := migrationTestClient(t, startTestDatabase(t))
	_, err := client.Pool.Exec(t.Context(), `CREATE TABLE documents (id UUID PRIMARY KEY)`)
	require.NoError(t, err)
	require.Error(t, client.RunMigrations(t.Context()))
	var tables int
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_name IN ('chunks', 'schema_migrations', 'document_fingerprints')`).Scan(&tables))
	require.Zero(t, tables, "failed migration left partially applied schema")
	var columns int
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='documents'`).Scan(&columns))
	require.Equal(t, 1, columns, "failed migration changed a table that was there before")
}

func TestPoolDefaultsApplyWhenAbsent(t *testing.T) {
	for _, url := range []string{
		"postgres://localhost/rag",
		"host=localhost dbname=rag",
		"postgres://user:pool_max_conns@localhost/rag",
	} {
		t.Run(url, func(t *testing.T) {
			config, err := poolConfig(url)
			require.NoError(t, err)
			require.EqualValues(t, 16, config.MaxConns)
			require.Equal(t, "30000", config.ConnConfig.RuntimeParams["statement_timeout"])
		})
	}
}

func TestURLSettingsOverrideDefaults(t *testing.T) {
	for _, url := range []string{
		"postgres://localhost/rag?pool_max_conns=7&statement_timeout=1200",
		"host=localhost dbname=rag pool_max_conns=7 statement_timeout=1200",
	} {
		t.Run(url, func(t *testing.T) {
			config, err := poolConfig(url)
			require.NoError(t, err)
			require.EqualValues(t, 7, config.MaxConns)
			require.Equal(t, "1200", config.ConnConfig.RuntimeParams["statement_timeout"])
		})
	}
	config, err := poolConfig("postgres://localhost/rag?statement_timeout=0")
	require.NoError(t, err)
	require.Equal(t, "0", config.ConnConfig.RuntimeParams["statement_timeout"])
	_, err = poolConfig("postgres://localhost/rag?pool_max_conns=invalid")
	require.Error(t, err)
}

func TestPoolDefaultYieldsToOptionsTimeout(t *testing.T) {
	isolatePostgresEnv(t)
	const absent = ""
	for _, tc := range []struct {
		name, url, pgoptions, want string
	}{
		{"URI options", "postgres://localhost/rag?options=-c%20statement_timeout%3D0", "", absent},
		{"keyword options", "host=localhost dbname=rag options='-c statement_timeout=0'", "", absent},
		{"keyword long switch", "host=localhost dbname=rag options='--statement-timeout=5s'", "", absent},
		{"options for another setting", "host=localhost dbname=rag options='-c work_mem=4MB'", "", "30000"},
		{"explicit setting wins over options", "host=localhost dbname=rag statement_timeout=1200 options='-c statement_timeout=0'", "", "1200"},
		{"empty setting yields to options", "host=localhost dbname=rag statement_timeout='' options='-c statement_timeout=0'", "", absent},
		{"empty setting without options", "host=localhost dbname=rag statement_timeout=''", "", "30000"},
		{"PGOPTIONS", "host=localhost dbname=rag", "-c statement_timeout=0", absent},
		{"options replace PGOPTIONS", "host=localhost dbname=rag options='-c work_mem=1MB'", "-c statement_timeout=0", "30000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGOPTIONS", tc.pgoptions)
			parsed, err := pgx.ParseConfig(tc.url)
			require.NoError(t, err)
			config, err := poolConfig(tc.url)
			require.NoError(t, err)
			params := config.ConnConfig.RuntimeParams
			require.Equal(t, parsed.RuntimeParams["options"], params["options"], "options must be sent unchanged")
			timeout, ok := params["statement_timeout"]
			if tc.want == absent {
				require.False(t, ok, "statement_timeout = %q, want no startup parameter", timeout)
				return
			}
			require.Equal(t, tc.want, timeout)
		})
	}
}

func TestMigrationFilesAreDiscoveredInOrder(t *testing.T) {
	files := fstest.MapFS{
		"migrations/012_later.sql": {Data: []byte("SELECT 12;")},
		"migrations/001_first.sql": {Data: []byte("SELECT 1;")},
		"migrations/006_next.sql":  {Data: []byte("SELECT 6;")},
	}
	migrations, err := loadMigrations(files)
	require.NoError(t, err)
	require.Len(t, migrations, 3)
	require.Equal(t, []int{1, 6, 12}, []int{migrations[0].version, migrations[1].version, migrations[2].version})
	require.Equal(t, "006_next.sql", migrations[1].name)
	require.Equal(t, "SELECT 6;", migrations[1].sql)
	require.Equal(t, "17db4fd369edb9244b9f91d9aeed145c3d04ad8ba6e95d06247f07a63527d11a", migrations[0].checksum)
}

func TestEvaluationMigrationInventory(t *testing.T) {
	migrations, err := loadMigrations(migrationFiles)
	require.NoError(t, err)

	names := make([]string, 0, len(migrations))
	for _, migration := range migrations {
		names = append(names, migration.name)
	}
	require.Subset(t, names, []string{
		"012_index_visibility.sql",
		"017_evaluation_fixtures.sql",
		"018_evaluation_vector_identity.sql",
		"019_evaluation_fixture_guards.sql",
		"025_hosted_vector_manifest.sql",
	})
}

func TestEmbeddedMigrationsIncludeIndexVisibilityAndSourceUploads(t *testing.T) {
	migrations, err := loadMigrations(migrationFiles)
	require.NoError(t, err)
	names := make(map[int]string, len(migrations))
	for _, migration := range migrations {
		names[migration.version] = migration.name
	}
	require.Equal(t, "012_index_visibility.sql", names[12])
	require.Equal(t, "014_source_uploads.sql", names[14])
}

func TestInvalidMigrationFilesAreRejected(t *testing.T) {
	for _, names := range [][]string{
		{"001_first.sql", "001_duplicate.sql"},
		{"invalid.sql"},
		{"01_short.sql"},
		{"001_Upper.sql"},
	} {
		t.Run(strings.Join(names, ","), func(t *testing.T) {
			files := fstest.MapFS{}
			for _, name := range names {
				files["migrations/"+name] = &fstest.MapFile{Data: []byte("SELECT 1;")}
			}
			_, err := loadMigrations(files)
			require.Error(t, err)
		})
	}
}

func TestUntaggedStampMigrationKeepsExistingRows(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationsExcept(t, c, 27)
	ctx := t.Context()
	id := uuid.NewString()
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id, content) VALUES ($1, 'existing')`, id)
	require.NoError(t, err)

	// A database deployed from a version with a higher migration number can
	// still apply this additive migration without rewriting documents.
	var before, after int64
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pg_relation_filenode('documents')::bigint`).Scan(&before))
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	var nullStamp bool
	var content string
	require.NoError(t, c.Pool.QueryRow(ctx, `
SELECT pg_relation_filenode('documents')::bigint, untagged_since IS NULL, content FROM documents WHERE id=$1`, id).
		Scan(&after, &nullStamp, &content))
	require.Equal(t, before, after)
	require.True(t, nullStamp)
	require.Equal(t, "existing", content)
}

func TestWriterOperationMigrationAppliesAfterLaterVersions(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationsExcept(t, c, 45, 50, settlementPagesMigration)
	ctx := t.Context()
	var recorded int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE version IN ('046','047','048')`).Scan(&recorded))
	require.Equal(t, 3, recorded)
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	var callbacks int
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
		callbacks++
		require.False(t, domain.HasExternalWriterDispatch(ctx))
		return nil
	}))
	require.Equal(t, 1, callbacks)
	require.NoError(t, c.FreezeWriters(ctx, "next"))
	require.NoError(t, c.ThawWriters(ctx))
	_, err := c.Pool.Exec(ctx, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	require.NoError(t, err)
	callbacks = 0
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
		callbacks++
		var pending *ErrWriterOperationsPending
		require.ErrorAs(t, c.FreezeWriters(ctx, "next"), &pending)
		require.EqualValues(t, 1, pending.Count)
		return nil
	}))
	require.Equal(t, 1, callbacks)
	require.NoError(t, c.FreezeWriters(ctx, "next"))
	require.NoError(t, c.ThawWriters(ctx))
}
