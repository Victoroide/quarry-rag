package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

var sheetBook = domain.FormatSheets([]domain.SheetTable{
	{Name: "Info", Titles: []string{"About"}},
	{Name: "Zurich", Titles: []string{"Shops"}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
	{Name: "Geneva", Titles: []string{"Shops"}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
})

func sheetChunks(ctx context.Context, t *testing.T, id domain.DocumentID, withoutLines bool) []domain.Chunk {
	t.Helper()
	c := chunker.NewChunker(512, 0)
	if withoutLines {
		c = c.WithoutSheetLines()
	}
	chunks, err := c.ChunkSheets(ctx, id, sheetBook, nil)
	require.NoError(t, err)
	for i := range chunks {
		chunks[i].Embedding = []float32{1, float32(i), 1}
	}
	return chunks
}

// storeSheets ingests the workbook as a worker does.
func storeSheets(ctx context.Context, t *testing.T, c *Client, withoutLines bool) domain.DocumentID {
	t.Helper()
	req := jobsRequest(sheetBook)
	req.Document.ID, req.CallerSupplied = domain.DocumentID(uuid.NewString()), true
	req.Document.FileType, req.Document.FileName = new("xlsx"), new("shops.xlsx")
	accepted, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	job, err := c.ClaimJob(ctx, "sheets", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	job.Document.WithoutSheetLines = withoutLines
	done, err := c.CompleteJob(ctx, *job, sheetChunks(ctx, t, job.Document.ID, withoutLines), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	return job.Document.ID
}

func headings(ctx context.Context, t *testing.T, c *Client, v *VectorStore, id domain.DocumentID) []string {
	t.Helper()
	hits, err := v.QueryFiltered(ctx, []float32{1, 1, 1}, 100, domain.VectorFilter{DocumentIDs: []string{string(id)}})
	require.NoError(t, err)
	for i := range hits {
		hits[i].Chunk.SheetLine = &domain.SheetLine{Text: "stale"} // No check may keep it.
	}
	visible, err := Visibility{Pool: c.Pool}.VisibleEvidence(ctx, hits)
	require.NoError(t, err)
	lines := make([]string, len(visible))
	for _, hit := range visible {
		if hit.Chunk.SheetLine != nil {
			lines[hit.Chunk.Index] = hit.Chunk.SheetLine.Text
		}
	}
	return lines
}

func TestSheetLinesFollowTheChunks(t *testing.T) {
	c, v, words := wordsDatabase(t)
	v.RouteCompletion()
	ctx := t.Context()
	id := storeSheets(ctx, t, c, true)
	require.Equal(t, make([]string, 5), headings(ctx, t, c, v, id))
	doc := loadStored(ctx, t, c, id)
	require.True(t, doc.Outdated, "a workbook without lines counts as outdated")
	require.False(t, doc.TextOutdated)
	want := sheetChunks(ctx, t, id, false)
	require.False(t, doc.SameCut(want))

	exchanged, err := c.ExchangeChunks(ctx, doc, "", want)
	require.NoError(t, err)
	require.True(t, exchanged)
	require.Equal(t, []string{"", "", "Zurich: Shops", "", "Geneva: Shops"}, headings(ctx, t, c, v, id))
	doc = loadStored(ctx, t, c, id)
	require.False(t, doc.Outdated)
	require.False(t, doc.SheetLinesDenied)
	require.True(t, doc.SameCut(want))
	snap, err := c.LoadDocumentSnapshot(ctx, string(id))
	require.NoError(t, err)
	for i := range want {
		require.Equal(t, want[i].SheetLine, doc.Chunks[i].SheetLine)
		require.Equal(t, want[i].SheetLine, snap.Chunks[i].SheetLine)
	}
	with, without := lineWords(t, words)
	require.Equal(t, []int{2, 0}, []int{with, without})

	vectors, err := c.StoredVectors(ctx, id, []int{2, 4})
	require.NoError(t, err)
	require.Equal(t, vectors[2].Text, vectors[4].Text)
	require.Equal(t, []float32{1, 2, 1}, vectors[2].Embedding)
	require.Equal(t, []float32{1, 4, 1}, vectors[4].Embedding, "equal rows of two sheets have a vector each")

	heads, err := c.SheetLineChunks(ctx, []string{string(want[1].ID), string(want[4].ID), "another key"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{string(want[4].ID): string(want[3].ID)}, heads)

	uploaded := loadStored(ctx, t, c, storeSheets(ctx, t, c, false))
	require.False(t, uploaded.Outdated)
	require.True(t, uploaded.SameCut(sheetChunks(ctx, t, uploaded.ID, false)))
}

// lineWords returns for each chunk with a line whether its words hold those of the line, and fails if they are of
// neither text.
func lineWords(t *testing.T, w *ChunkWords) (with, without int) {
	t.Helper()
	rows, err := w.client.Pool.Query(t.Context(), `SELECT c.text,c.sheet_line,w.words::text FROM chunks c JOIN chunk_words w ON w.chunk_id=replace(c.id::text,'-','')
		WHERE c.sheet_line IS NOT NULL`)
	require.NoError(t, err)
	var text, line, words string
	_, err = pgx.ForEachRow(rows, []any{&text, &line, &words}, func() error {
		switch words {
		case wordVector(line + "\n" + text):
			with++
		case wordVector(text):
			without++
		default:
			t.Errorf("the words of %q belong to another text", text)
		}
		return nil
	})
	require.NoError(t, err)
	return with, without
}

// wordCount024 is the statement by which release 0.24.0 counts the chunks without words. One such chunk turns off
// its word search for the whole store.
const wordCount024 = `SELECT count(*) FILTER (WHERE w.chunk_id IS NULL) FROM "chunk_vectors" v LEFT JOIN "chunk_words" w ON w.chunk_id=v.chunk_id AND w.rules=1`

func TestAnEarlierReleaseKeepsItsWordSearchBesideWorkbooks(t *testing.T) {
	c, v, words := wordsDatabase(t)
	v.RouteCompletion()
	ctx := t.Context()
	storeSheets(ctx, t, c, false)
	storeCut(ctx, t, c, recutText, 40)
	missing := func() int64 {
		t.Helper()
		state, err := words.State(ctx)
		require.NoError(t, err)
		require.Equal(t, scanOne[int64](ctx, t, c, wordCount024), state.Missing)
		return state.Missing
	}
	require.Zero(t, missing())
	with, without := lineWords(t, words)
	require.Equal(t, []int{2, 0}, []int{with, without})

	// After a return from an earlier release, only a new table brings back the words of the lines.
	require.NoError(t, words.Drop(ctx))
	require.NoError(t, words.Create(ctx))
	require.EqualValues(t, 6, missing())
	added, _, err := words.AddMissing(ctx, "", 100)
	require.NoError(t, err)
	require.Equal(t, 6, added)
	require.Zero(t, missing())
	with, without = lineWords(t, words)
	require.Equal(t, []int{2, 0}, []int{with, without})
}

// The login of make words can have rights on the vectors and the words only. It works on without the lines.
func TestWordsWithoutTheRightOnTheLines(t *testing.T) {
	c, v, words := wordsDatabase(t)
	v.RouteCompletion()
	ctx := t.Context()
	storeSheets(ctx, t, c, false)
	grantExec(t, c, `DELETE FROM chunk_words`)
	roles := newGrantRoles(t, c.Pool.Config().ConnString(), "words")
	grantExec(t, c, roles.sql(`CREATE ROLE {words}; GRANT USAGE ON SCHEMA public TO {words};
		GRANT SELECT,UPDATE ON chunk_vectors TO {words}; GRANT SELECT,INSERT,UPDATE ON chunk_words TO {words}`))
	login := chunkWords(roleClient(t, c, roles.name("words")), "chunk_vectors")
	state, err := login.State(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 5, state.Missing)
	added, _, err := login.AddMissing(ctx, "", 100)
	require.NoError(t, err)
	require.Equal(t, 5, added)
	with, without := lineWords(t, words)
	require.Equal(t, []int{0, 2}, []int{with, without})
}

// An update gives no new right to a login with rights on single columns. Its uploads go on without
// the lines, and everything that would have to know them names the grant.
func TestLoginWithoutTheSheetLines(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	lined := storeSheets(ctx, t, c, false)
	serving, roles := publishedServingClient(t, c)
	login := pgx.Identifier{roles.name("quarry_service")}.Sanitize()
	rightsWithout(t, c, login, "sheet_line", "sheet_line_chunk")

	allowed, err := serving.MayStoreSheetLines(ctx)
	require.NoError(t, err)
	require.False(t, allowed)
	id := storeSheets(ctx, t, serving, true)
	require.True(t, loadStored(ctx, t, c, id).Outdated)
	require.True(t, loadStored(ctx, t, serving, id).SheetLinesDenied)
	require.Equal(t, make([]string, 5), headings(ctx, t, serving, v, lined))
	heads, err := serving.SheetLineChunks(ctx, []string{"a"})
	require.NoError(t, err)
	require.Empty(t, heads)

	grantExec(t, c, sheetLineGrant+` TO `+login)
	serving.Pool.rowRights.Store(nil) // A minute later.
	allowed, err = serving.MayStoreSheetLines(ctx)
	require.NoError(t, err)
	require.True(t, allowed)
	storeSheets(ctx, t, serving, false)
	require.Equal(t, []string{"", "", "Zurich: Shops", "", "Geneva: Shops"}, headings(ctx, t, serving, v, lined))
}

// A reindex has to know which vectors hold a line, so its login needs the right to read the columns.
func TestReindexLoginWithoutTheSheetLines(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	lined := storeSheets(ctx, t, c, false)
	reindex, role := provisionReindexRole(t, c)
	grantExec(t, c, replaceReindexRole(readPublishedReindexGrantBlocks(t).base, role, "g2"))
	login := pgx.Identifier{role}.Sanitize()
	rightsWithout(t, c, login, "sheet_line", "sheet_line_chunk")
	_, err := reindex.LoadDocumentSnapshot(ctx, string(lined))
	require.ErrorIs(t, err, ErrSheetLinesDenied)
	require.NotErrorIs(t, err, ErrEmbeddedNameDenied)
	grantExec(t, c, `GRANT SELECT (sheet_line, sheet_line_chunk) ON chunks TO `+login)
	snap, err := reindex.LoadDocumentSnapshot(ctx, string(lined))
	require.NoError(t, err)
	require.Equal(t, sheetChunks(ctx, t, lined, false)[2].SheetLine, snap.Chunks[2].SheetLine)

	// Another missing right is not taken for that on the names.
	grantExec(t, c, `REVOKE ALL ON hosted_vector_revisions FROM `+login)
	_, err = reindex.LoadDocumentSnapshot(ctx, string(lined))
	requireSQLState(t, err, "42501")
	require.NotErrorIs(t, err, ErrEmbeddedNameDenied)
}

func TestAMissingRightNamesItsOwnTable(t *testing.T) {
	denied := func(message string) error {
		return fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: sqlStateInsufficientPrivilege, Message: message})
	}
	for message, names := range map[string]bool{
		"permission denied for table documents":               true,
		"keine Berechtigung für Tabelle »documents«":          true,
		"permission denied for table hosted_vector_revisions": false,
		"permission denied for table waiting_documents":       false,
	} {
		require.Equal(t, names, errors.Is(embeddedNameError(denied(message)), ErrEmbeddedNameDenied), message)
	}
	require.ErrorIs(t, sheetLineError(denied("permission denied for table chunks")), ErrSheetLinesDenied)
	require.NotErrorIs(t, sheetLineError(denied("permission denied for table documents")), ErrSheetLinesDenied)
	require.ErrorContains(t, sheetLineError(&pgconn.PgError{Code: sqlStateUndefinedColumn}), "lacks migration 060")
}

// The hits of a grants query get the line through the same check as those of any other.
func TestSheetLineArrivesWithGrants(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	grantExec(t, f.c, `UPDATE chunks SET sheet_line='2023: Shops',sheet_line_chunk=0 WHERE document_id=$1`, f.own)
	candidates, err := f.vectors.QueryFiltered(ctx, retrievalQuery, 10, domain.VectorFilter{DocumentIDs: []string{f.own}})
	require.NoError(t, err)
	serving, _ := publishedServingClient(t, f.c)
	hits, err := GrantReader{Pool: serving.Pool}.Evidence(f.owner, "", "").Visibility.VisibleEvidence(ctx, candidates)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, &domain.SheetLine{Text: "2023: Shops"}, hits[0].Chunk.SheetLine)
}

// The migration rewrites no row, and a statement of the release before still works after it.
func TestSheetLineMigrationKeepsRowsAndOlderWriters(t *testing.T) {
	c, ctx := migrationTestClient(t, startTestDatabase(t)), t.Context()
	applyMigrationPrefix(t, c, 59)
	document := uuid.NewString()
	grantExec(t, c, `INSERT INTO documents(id,content,status) VALUES($1,'stored text','completed')`, document)
	const older = `INSERT INTO chunks(id,document_id,chunk_index,text,token_count,table_row_first,table_row_last) VALUES($1,$2,$3,'text',1,1,1)`
	grantExec(t, c, older, uuid.NewString(), document, 0)
	allowed, err := c.MayStoreSheetLines(ctx)
	require.NoError(t, err, "server check can run before the migration")
	require.False(t, allowed)
	const storage = `SELECT relfilenode::bigint FROM pg_class WHERE oid='chunks'::regclass`
	before := scanOne[int64](ctx, t, c, storage)
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	require.Equal(t, before, scanOne[int64](ctx, t, c, storage), "the table was rewritten")
	grantExec(t, c, older, uuid.NewString(), document, 1)
	require.EqualValues(t, 2, scanOne[int64](ctx, t, c, `SELECT count(*) FROM chunks WHERE sheet_line IS NULL AND sheet_line_chunk IS NULL`))
	allowed, err = c.MayStoreSheetLines(ctx)
	require.NoError(t, err)
	require.True(t, allowed, "an answer from before the migration does not stay")
}

func TestTheNumberBeforeTheLinesIsBelowThePresentOne(t *testing.T) {
	for _, fileType := range []extractor.FileType{extractor.FileTypeXLSX, extractor.FileTypeODS} {
		rules := extractor.CurrentRules(fileType)
		require.Less(t, extractor.VersionBeforeSheetLines, rules.Version)
		require.LessOrEqual(t, rules.Text, extractor.VersionBeforeSheetLines, "the stored text only needs a new cut")
	}
}

func TestSameCutLooksAtTheLine(t *testing.T) {
	line := func(text string, chunk int) []domain.Chunk {
		return []domain.Chunk{{Text: "a", SheetLine: &domain.SheetLine{Text: text, Chunk: chunk}}}
	}
	doc := StoredDocument{Chunks: line("2023", 1)}
	require.True(t, doc.SameCut(line("2023", 1)))
	for _, cut := range [][]domain.Chunk{line("2024", 1), line("2023", 2), {{Text: "a"}}} {
		require.False(t, doc.SameCut(cut))
		require.False(t, (&StoredDocument{Chunks: cut}).SameCut(doc.Chunks))
	}
}

func TestWordsOfAChunkHoldItsLine(t *testing.T) {
	require.Equal(t, "Town: Aach", wordsOf(domain.Chunk{Text: "Town: Aach"}))
	require.Equal(t, "2023: Shops\nTown: Aach", wordsOf(domain.Chunk{Text: "Town: Aach", SheetLine: &domain.SheetLine{Text: "2023: Shops"}}))
}
