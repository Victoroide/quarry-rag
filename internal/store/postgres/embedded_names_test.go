package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const pumpManual = "pump-7\nMaintenance of the pump"

// completeNamed ingests a text as a worker does whose vectors hold a name.
func completeNamed(ctx context.Context, t *testing.T, c *Client, name string) (domain.DocumentID, bool, error) {
	t.Helper()
	accepted, err := c.AcceptDocument(ctx, jobsRequest(recutText+" "+uuid.NewString()))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	job, err := c.ClaimJob(ctx, "named", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, accepted.DocumentID, job.Document.ID)
	job.Document.EmbeddedName = name
	done, err := c.CompleteJob(ctx, *job, recutChunks(ctx, job.Document.ID, job.Document.Content, 40), domain.IndexObservation{})
	return job.Document.ID, done, err
}

// storedName reads the column itself, which is NULL and never empty without a name.
func storedName(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) (name *string) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT embedded_name FROM documents WHERE id=$1`, string(id)).Scan(&name))
	return name
}

func TestCompletionStoresTheEmbeddedName(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	named, done, err := completeNamed(ctx, t, c, pumpManual)
	require.NoError(t, err)
	require.True(t, done)
	plain, done, err := completeNamed(ctx, t, c, "")
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, new(pumpManual), storedName(ctx, t, c, named))
	require.Nil(t, storedName(ctx, t, c, plain))

	want := map[domain.DocumentID]string{named: pumpManual, plain: ""}
	revisions, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, revisions, len(want))
	for _, revision := range revisions {
		require.Equal(t, want[domain.DocumentID(revision.ID)], revision.EmbeddedName)
	}
	for id, name := range want {
		require.Equal(t, name, loadStored(ctx, t, c, id).EmbeddedName)
		snapshot, loadErr := c.LoadDocumentSnapshot(ctx, string(id))
		require.NoError(t, loadErr)
		require.Equal(t, name, snapshot.EmbeddedName)
	}

	names, err := c.EmbeddedNames(ctx, []domain.DocumentID{plain, named, domain.DocumentID(uuid.NewString()), named})
	require.NoError(t, err)
	require.Equal(t, map[domain.DocumentID]string{named: pumpManual}, names)
	names, err = c.EmbeddedNames(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, names)
	_, err = c.EmbeddedNames(ctx, []domain.DocumentID{"no-uuid"})
	require.Error(t, err)
	count, err := c.CountNamedDocuments(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestExchangeChangesTheEmbeddedName(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	for i, name := range []string{"", pumpManual, pumpManual, "pump-7", ""} {
		size := 12 + 28*(i%2)
		exchanged, err := c.ExchangeChunks(ctx, loadStored(ctx, t, c, id), name, recutChunks(ctx, id, recutText, size))
		require.NoError(t, err)
		require.True(t, exchanged)
		require.Equal(t, name, loadStored(ctx, t, c, id).EmbeddedName)
		require.Equal(t, name == "", storedName(ctx, t, c, id) == nil)
		require.True(t, loadStored(ctx, t, c, id).SameCut(recutChunks(ctx, id, recutText, size)))
	}
}

// Another command exchanged the vectors for others with the same chunks and another name.
func TestExchangeNoticesAnotherEmbeddedName(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	doc := loadStored(ctx, t, c, id)
	grantExec(t, c, `UPDATE documents SET embedded_name=$2 WHERE id=$1`, string(id), pumpManual)
	exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, recutText, 12))
	require.NoError(t, err)
	require.False(t, exchanged)
	marked, err := c.MarkCurrent(ctx, doc)
	require.NoError(t, err)
	require.False(t, marked)
	require.Equal(t, new(pumpManual), storedName(ctx, t, c, id))
	require.True(t, loadStored(ctx, t, c, id).SameCut(recutChunks(ctx, id, recutText, 40)))

	marked, err = c.MarkCurrent(ctx, loadStored(ctx, t, c, id))
	require.NoError(t, err)
	require.True(t, marked)
}

// An update gives no new right to a login with rights on single columns, such as that of an older replica.
// It goes on storing documents without a name.
func TestLoginWithoutTheEmbeddedName(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	serving, roles := publishedServingClient(t, c)
	login := pgx.Identifier{roles.name("quarry_service")}.Sanitize()
	rightsWithout(t, c, login, "embedded_name")

	plain, done, err := completeNamed(ctx, t, serving, "")
	require.NoError(t, err)
	require.True(t, done)
	const missing = "SELECT (embedded_name) on documents"
	_, err = serving.LoadStoredDocument(ctx, string(plain))
	requireSQLState(t, err, "42501")
	require.ErrorContains(t, err, missing)
	_, err = serving.EmbeddedNames(ctx, []domain.DocumentID{plain})
	requireSQLState(t, err, "42501")
	require.ErrorIs(t, err, ErrEmbeddedNameDenied)
	require.ErrorContains(t, err, missing)
	// The servers read no revisions, so the login of a reindex has one more right.
	grantExec(t, c, `GRANT SELECT ON hosted_vector_revisions TO `+login)
	_, err = serving.DocumentRevisions(ctx, "", 10)
	requireSQLState(t, err, "42501")
	require.ErrorContains(t, err, missing)
	_, err = serving.LoadDocumentSnapshot(ctx, string(plain))
	requireSQLState(t, err, "42501")
	require.ErrorContains(t, err, missing)

	grantExec(t, c, `GRANT SELECT (embedded_name) ON documents TO `+login)
	require.Empty(t, loadStored(ctx, t, serving, plain).EmbeddedName)
	names, err := serving.EmbeddedNames(ctx, []domain.DocumentID{plain})
	require.NoError(t, err)
	require.Empty(t, names)

	_, _, err = completeNamed(ctx, t, serving, pumpManual)
	requireSQLState(t, err, "42501")
	require.ErrorIs(t, serving.CheckNameWriter(ctx), ErrNamesNotWritable)
	// This login writes no vectors itself. An exchange does, so it needs these rights too.
	grantExec(t, c, `GRANT INSERT, UPDATE, DELETE ON `+pgx.Identifier{serving.vectorTargetTable()}.Sanitize()+` TO `+login)
	require.NoError(t, serving.CheckExchangeRights(ctx, false), "exchanges that change no name need no new right")
	require.ErrorContains(t, serving.CheckExchangeRights(ctx, true), "the login needs UPDATE (embedded_name) on documents;")
	grantExec(t, c, `GRANT UPDATE (embedded_name) ON documents TO `+login)
	require.NoError(t, serving.CheckExchangeRights(ctx, true))
	require.NoError(t, serving.CheckNameWriter(ctx))
	named, done, err := completeNamed(ctx, t, serving, pumpManual)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, pumpManual, loadStored(ctx, t, serving, named).EmbeddedName)
}

func TestStoredDocumentHasItsFileName(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	require.Nil(t, loadStored(ctx, t, c, id).FileName, "a text sent as JSON has none")
	grantExec(t, c, `UPDATE documents SET file_name='Pump KX-200.docx' WHERE id=$1`, string(id))
	require.Equal(t, new("Pump KX-200.docx"), loadStored(ctx, t, c, id).FileName)
}

// A completion of the release before holds documents while the migration waits, and searches still read
// them. The migration rewrites no row, and a statement of that release still works after it.
func TestEmbeddedNameMigrationKeepsRowsAndOlderWriters(t *testing.T) {
	c, ctx := migrationTestClient(t, startTestDatabase(t)), t.Context()
	applyMigrationPrefix(t, c, 58)
	const older = `INSERT INTO documents(id,content,status) VALUES($1,'stored text','completed')`
	first, second, third := uuid.NewString(), uuid.NewString(), uuid.NewString()
	grantExec(t, c, older, first)
	names, err := c.EmbeddedNames(ctx, []domain.DocumentID{domain.DocumentID(first)})
	require.NoError(t, err, "server check can run before the migration")
	require.Empty(t, names)
	const storage = `SELECT relfilenode::bigint FROM pg_class WHERE oid='documents'::regclass`
	before := scanOne[int64](ctx, t, c, storage)

	writer, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackIngestTx(ctx, writer)
	_, err = writer.Exec(ctx, older, second)
	require.NoError(t, err)
	migrated := make(chan error, 1)
	go func() { migrated <- c.RunMigrations(ctx) }()
	waitUntilBlocking(ctx, t, c, writer)
	reading, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.EqualValues(t, 1, scanOne[int64](reading, t, c, `SELECT count(*) FROM documents`))
	_, err = writer.Exec(ctx, `UPDATE documents SET updated_at=NOW() WHERE id=$1`, second)
	require.NoError(t, err)
	require.NoError(t, writer.Commit(ctx))
	require.NoError(t, <-migrated)
	requireRecordedMigrations(t, c)

	require.Equal(t, before, scanOne[int64](ctx, t, c, storage), "the table was rewritten")
	grantExec(t, c, older, third)
	for _, id := range []string{first, second, third} {
		require.Nil(t, storedName(ctx, t, c, domain.DocumentID(id)))
	}
}

// A reindex compares these values with those that an earlier release recorded. They were
// calculated from the definition of the hash as it was before migration 059.
func TestRevisionsKeepTheirValue(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	const id = "6a1f2c04-0000-4000-8000-000000000001"
	grantExec(t, c, `INSERT INTO documents(id,incarnation,content,status,collection,doc_type,chunk_count)
		VALUES($1,'6a1f2c04-0000-4000-8000-000000000002','body','completed','plant','manual',2)`, id)
	grantExec(t, c, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES
		('6a1f2c04-0000-4000-8000-000000000003',$1,0,'The pump runs at 4 bar.',7),
		('6a1f2c04-0000-4000-8000-000000000004',$1,1,'The valve opens at 6 bar.',7)`, id)
	check := func(want, name string) {
		t.Helper()
		revisions, err := c.DocumentRevisions(ctx, "", 10)
		require.NoError(t, err)
		require.Len(t, revisions, 1)
		require.Equal(t, want, revisions[0].Revision)
		require.Equal(t, name, revisions[0].EmbeddedName)
	}
	const untagged = "56e9ef8fe6e915ee5212a0e30d914410f7b61a32bf8122647caf4630e7f58c94"
	check(untagged, "")
	// The IDs of the chunks tell vectors with a name from others, so the hash does not need it.
	grantExec(t, c, `UPDATE documents SET embedded_name=$2 WHERE id=$1`, id, pumpManual)
	check(untagged, pumpManual)

	grantExec(t, c, `UPDATE documents SET embedded_name=NULL,scoped_vectors=TRUE,vector_attempt='6a1f2c04-0000-4000-8000-000000000005' WHERE id=$1`, id)
	check("6ed2d3e32c957343714a91a5811632d65a0649b35d282256d2df0703110be0a9", "")
}
