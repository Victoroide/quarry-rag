package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func tableChunks(ctx context.Context, t *testing.T, id domain.DocumentID, text string, size int) []domain.Chunk {
	t.Helper()
	chunks, err := chunker.NewChunker(size, 0).ChunkTable(ctx, id, text, nil)
	require.NoError(t, err)
	for i := range chunks {
		chunks[i].Embedding = []float32{1, float32(size), float32(i)}
	}
	return chunks
}

// storeTable ingests a table as a worker does.
func storeTable(ctx context.Context, t *testing.T, c *Client, text string, size int) domain.DocumentID {
	t.Helper()
	req := jobsRequest(text)
	req.CallerSupplied, req.Document.FileType, req.Document.FileName = true, new("csv"), new("prices.csv")
	accepted, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	job, err := c.ClaimJob(ctx, "table-test", time.Minute, 5)
	require.NoError(t, err)
	done, err := c.CompleteJob(ctx, *job, tableChunks(ctx, t, job.Document.ID, text, size), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	return job.Document.ID
}

func rowsOfHits(ctx context.Context, t *testing.T, c *Client, v *VectorStore, id domain.DocumentID) []domain.TableRows {
	t.Helper()
	hits, err := v.QueryFiltered(ctx, []float32{1, 1, 1}, 100, domain.VectorFilter{DocumentIDs: []string{string(id)}})
	require.NoError(t, err)
	for i := range hits {
		hits[i].Chunk.TableRows = &domain.TableRows{First: 7, Last: 7, Total: 7} // No check may keep it.
	}
	visible, err := Visibility{Pool: c.Pool}.VisibleEvidence(ctx, hits)
	require.NoError(t, err)
	require.Len(t, visible, len(hits))
	rows := make([]domain.TableRows, len(visible))
	for _, hit := range visible {
		if hit.Chunk.TableRows != nil {
			rows[hit.Chunk.Index] = *hit.Chunk.TableRows
		}
	}
	return rows
}

// The rows of each chunk and their number come with the evidence, and follow a new cut.
func TestTableRowsFollowTheChunks(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	var b strings.Builder
	b.WriteString("Article\tPrice")
	for i := range 40 {
		fmt.Fprintf(&b, "\nA%d\t%d,50", i, i)
	}
	id := storeTable(ctx, t, c, b.String(), 64)
	check := func(size int) {
		t.Helper()
		var want []domain.TableRows
		for _, chunk := range tableChunks(ctx, t, id, b.String(), size) {
			want = append(want, domain.TableRows{First: chunk.TableRows.First, Last: chunk.TableRows.Last, Total: 40})
		}
		require.Greater(t, len(want), 1)
		require.Equal(t, want, rowsOfHits(ctx, t, c, v, id))
		summary, err := c.GetDocumentSummary(ctx, id)
		require.NoError(t, err)
		require.Equal(t, new(40), summary.TableRows)
	}
	check(64)

	doc := loadStored(ctx, t, c, id)
	require.True(t, doc.SameCut(tableChunks(ctx, t, id, doc.Text, 64)))
	exchanged, err := c.ExchangeChunks(ctx, doc, "", tableChunks(ctx, t, id, doc.Text, 30))
	require.NoError(t, err)
	require.True(t, exchanged)
	check(30)

	// A server from before the numbers stored the same chunks without them. A new cut adds them.
	grantExec(t, c, `UPDATE chunks SET table_row_first=NULL,table_row_last=NULL WHERE document_id=$1`, string(id))
	grantExec(t, c, `UPDATE documents SET table_rows=NULL WHERE id=$1`, string(id))
	require.Equal(t, make([]domain.TableRows, len(tableChunks(ctx, t, id, doc.Text, 30))), rowsOfHits(ctx, t, c, v, id))
	doc = loadStored(ctx, t, c, id)
	require.False(t, doc.SameCut(tableChunks(ctx, t, id, doc.Text, 30)))
	exchanged, err = c.ExchangeChunks(ctx, doc, "", tableChunks(ctx, t, id, doc.Text, 30))
	require.NoError(t, err)
	require.True(t, exchanged)
	check(30)
}

func TestOtherDocumentsHaveNoTableRows(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	for _, rows := range rowsOfHits(ctx, t, c, v, id) {
		require.Zero(t, rows)
	}
	summary, err := c.GetDocumentSummary(ctx, id)
	require.NoError(t, err)
	require.Nil(t, summary.TableRows)
}

// The published roles read the numbers without a new privilege, and only of documents they may see.
func TestTableRowsOfASubject(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	grantExec(t, f.c, `UPDATE chunks SET table_row_first=2,table_row_last=3 WHERE document_id=$1`, f.own)
	grantExec(t, f.c, `UPDATE documents SET table_rows=5 WHERE id=$1`, f.own)
	candidates, err := f.vectors.QueryFiltered(ctx, retrievalQuery, 10, domain.VectorFilter{})
	require.NoError(t, err)
	serving, _ := publishedServingClient(t, f.c)
	reader := GrantReader{Pool: serving.Pool}
	for principal, sees := range map[domain.Principal]bool{f.owner: true, f.peer: false} {
		hits, visibleErr := reader.Evidence(principal, "", "").Visibility.VisibleEvidence(ctx, candidates)
		require.NoError(t, visibleErr)
		require.Equal(t, sees, slices.Contains(documentIDs(hits), f.own))
		for _, hit := range hits {
			if string(hit.Chunk.DocumentID) == f.own {
				require.Equal(t, &domain.TableRows{First: 2, Last: 3, Total: 5}, hit.Chunk.TableRows)
			} else {
				require.Nil(t, hit.Chunk.TableRows)
			}
		}
		page, listErr := serving.ListScopedDocumentsPage(ctx, principal, "", 10, "", false)
		require.NoError(t, listErr)
		listed := false
		for _, summary := range page.Documents {
			if summary.ID == f.own {
				listed = true
				require.Equal(t, new(5), summary.TableRows)
			} else {
				require.Nil(t, summary.TableRows)
			}
		}
		require.Equal(t, sees, listed)
	}
}

// The exchange of a hosted index writes the number of rows too, and one of another document leaves it empty.
func TestTableRowsFollowAHostedExchange(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			id, _ := storeHosted(ctx, t, c, form, recutText+name, 40)
			for _, step := range []struct {
				size int
				rows bool
			}{{20, false}, {12, true}} {
				cut := beginHosted(ctx, t, c, id, step.size, exchangeHold)
				require.NotNil(t, cut.exchange)
				var total *int
				if step.rows {
					total = new(len(cut.chunks))
					for i := range cut.chunks {
						cut.chunks[i].TableRows = &domain.TableRows{First: i + 1, Last: i + 1}
						cut.chunks[i].SourceLineBoundaries = nil // A table has none.
					}
				}
				published, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
				require.NoError(t, err)
				require.True(t, published)
				require.NoError(t, c.EndHostedExchange(ctx, cut.exchange, false))
				summary, err := c.GetDocumentSummary(ctx, id)
				require.NoError(t, err)
				require.Equal(t, total, summary.TableRows)
				require.True(t, loadHosted(ctx, t, c, id).SameCut(cut.chunks))
			}
		})
	}
}

// rightsBeforeTheRowNumbers leaves a login the rights on every column but those of migration 057.
func rightsBeforeTheRowNumbers(t *testing.T, c *Client, login string) {
	t.Helper()
	rightsWithout(t, c, login, "table_rows", "table_row_first", "table_row_last")
}

// rightsWithout leaves a login the rights on every other column of documents and chunks.
func rightsWithout(t *testing.T, c *Client, login string, columns ...string) {
	t.Helper()
	for _, table := range []string{"documents", "chunks"} {
		var before string
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT string_agg(quote_ident(attname),',') FROM pg_attribute
			WHERE attrelid=to_regclass($1) AND attnum>0 AND NOT attisdropped AND attname<>ALL($2::text[])`, table, columns).Scan(&before))
		grantExec(t, c, `REVOKE SELECT, INSERT, UPDATE ON `+table+` FROM `+login)
		grantExec(t, c, `GRANT SELECT (`+before+`), INSERT (`+before+`), UPDATE (`+before+`) ON `+table+` TO `+login)
	}
}

// An update gives no new right to a login with rights on single columns. It keeps its searches, its listing and the
// status of its documents, without the numbers, until somebody grants them.
func TestLoginWithoutTheRowNumbers(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	grantExec(t, f.c, `UPDATE chunks SET table_row_first=2,table_row_last=3 WHERE document_id=$1`, f.own)
	grantExec(t, f.c, `UPDATE documents SET table_rows=5,metadata='{"kind":"table"}' WHERE id=$1`, f.own)
	candidates, err := f.vectors.QueryFiltered(ctx, retrievalQuery, 10, domain.VectorFilter{DocumentIDs: []string{f.own}})
	require.NoError(t, err)
	serving, roles := publishedServingClient(t, f.c)
	login := pgx.Identifier{roles.name("quarry_service")}.Sanitize()
	rightsBeforeTheRowNumbers(t, f.c, login)
	reader := GrantReader{Pool: serving.Pool}
	check := func(rows *domain.TableRows, total *int) {
		t.Helper()
		serving.Pool.rowRights.Store(nil) // A minute later.
		for _, visibility := range []domain.EvidenceVisibility{Visibility{Pool: serving.Pool}, reader.Evidence(f.owner, "", "").Visibility} {
			hits, visibleErr := visibility.VisibleEvidence(ctx, candidates)
			require.NoError(t, visibleErr)
			require.Len(t, hits, 1)
			require.Equal(t, rows, hits[0].Chunk.TableRows)
		}
		listed, listErr := serving.ListDocumentsPage(ctx, "", 100)
		require.NoError(t, listErr)
		scoped, listErr := serving.ListScopedDocumentsPage(ctx, f.owner, "", 100, "", false)
		require.NoError(t, listErr)
		require.NoError(t, serving.StreamDocuments(ctx, func(summary domain.DocumentSummary) error {
			listed = append(listed, summary)
			return nil
		}))
		found := 0
		for _, summary := range append(listed, scoped.Documents...) {
			if summary.ID == f.own {
				found++
				require.Equal(t, total, summary.TableRows)
			}
		}
		require.Equal(t, 3, found)
		summary, statusErr := serving.GetDocumentSummary(ctx, domain.DocumentID(f.own))
		require.NoError(t, statusErr)
		require.Equal(t, total, summary.TableRows)
		status, statusErr := serving.GetScopedDocumentSummary(ctx, f.owner, domain.DocumentID(f.own), false)
		require.NoError(t, statusErr)
		require.Equal(t, total, status.Document.TableRows)
		searched, searchErr := serving.FindDocuments(ctx, domain.DocumentSearch{Limit: 100, IncludeMetadata: true,
			Conditions: []domain.MetadataCondition{{Key: "kind", Op: domain.MetadataEqual, Value: "table"}}})
		require.NoError(t, searchErr)
		require.Len(t, searched.Documents, 1)
		require.Equal(t, total, searched.Documents[0].TableRows)
	}
	check(nil, nil)
	grantExec(t, f.c, `GRANT SELECT (table_rows) ON documents TO `+login)
	check(nil, new(5))
	grantExec(t, f.c, `GRANT SELECT (table_row_first, table_row_last) ON chunks TO `+login)
	check(&domain.TableRows{First: 2, Last: 3, Total: 5}, new(5))
}

// Such a login goes on storing and cutting every other document. Only a table needs the rights to write the numbers.
func TestLoginWithoutTheRowNumbersStoresDocuments(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	serving, roles := publishedServingClient(t, c)
	login := pgx.Identifier{roles.name("quarry_service")}.Sanitize()
	rightsBeforeTheRowNumbers(t, c, login)
	accept := func(text string, fileType *string) domain.Job {
		t.Helper()
		req := jobsRequest(text)
		req.Document.FileType = fileType
		accepted, err := serving.AcceptDocument(ctx, req)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
		job, err := serving.ClaimJob(ctx, "columns", time.Minute, 5)
		require.NoError(t, err)
		require.NotNil(t, job)
		return *job
	}

	text := accept(recutText, new("text"))
	done, err := serving.CompleteJob(ctx, text, recutChunks(ctx, text.Document.ID, recutText, 40), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	doc := loadStored(ctx, t, serving, text.Document.ID)
	require.True(t, doc.SameCut(recutChunks(ctx, text.Document.ID, recutText, 40)))
	require.True(t, doc.RowNumbersDenied)
	require.False(t, loadStored(ctx, t, c, text.Document.ID).RowNumbersDenied)

	const rows = "Article\tPrice\nA17\t16,50\nA18\t19,00"
	table := accept(rows, new("csv"))
	chunks := tableChunks(ctx, t, table.Document.ID, rows, 64)
	_, err = serving.CompleteJob(ctx, table, chunks, domain.IndexObservation{})
	requireSQLState(t, err, "42501")
	grantExec(t, c, `GRANT INSERT (table_row_first, table_row_last) ON chunks TO `+login)
	_, err = serving.CompleteJob(ctx, table, chunks, domain.IndexObservation{})
	requireSQLState(t, err, "42501")
	grantExec(t, c, `GRANT UPDATE (table_rows) ON documents TO `+login)
	done, err = serving.CompleteJob(ctx, table, chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	summary, err := c.GetDocumentSummary(ctx, table.Document.ID)
	require.NoError(t, err)
	require.Equal(t, new(2), summary.TableRows)
}

// Only the first of many queries looks at the rights, and a look before the migration does not count.
func TestTheRightsOnRowNumbersAreReadOnce(t *testing.T) {
	recorder := &statementRecorder{}
	c, err := NewClient(t.Context(), startTestDatabase(t), WithQueryTracer(recorder))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	rights, err := c.Pool.tableRowRights(t.Context(), c.Pool)
	require.NoError(t, err)
	require.Zero(t, rights)
	require.NoError(t, c.RunMigrations(t.Context()))
	recorder.statements = nil
	for range 3 {
		_, err = c.ListDocumentsPage(t.Context(), "", 10)
		require.NoError(t, err)
	}
	require.Len(t, recorder.statements, 4)
	require.True(t, c.Pool.rowRights.Load().hits)
	c.Pool.rowRights.Load().until = time.Now()
	_, err = c.GetDocumentSummary(t.Context(), listingFirstID)
	require.NoError(t, err)
	require.Len(t, recorder.statements, 6, "a new grant counts after a while")
}
