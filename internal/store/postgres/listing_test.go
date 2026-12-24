package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const listingFirstID = "00000000-0000-4000-8000-000000000001"
const listingSecondID = "00000000-0000-4000-8000-000000000002"
const listingThirdID = "00000000-0000-4000-8000-000000000003"

func listingDatabase(t *testing.T) (*Client, domain.DocumentLister) {
	t.Helper()
	c, err := NewClient(t.Context(), startTestDatabase(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	lister, ok := any(c).(domain.DocumentLister)
	require.True(t, ok, "PostgreSQL must support document summaries")
	for _, id := range []string{listingThirdID, listingFirstID, listingSecondID} {
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO documents(id, content, status) VALUES ($1,'private text','processing')`, id)
		require.NoError(t, err)
	}
	return c, lister
}

func TestStreamDocumentsOrdersByID(t *testing.T) {
	_, lister := listingDatabase(t)
	var ids []string
	require.NoError(t, lister.StreamDocuments(t.Context(), func(doc domain.DocumentSummary) error {
		ids = append(ids, doc.ID)
		require.Equal(t, "processing", doc.Status)
		require.Equal(t, "document", doc.DocType)
		require.False(t, doc.CreatedAt.IsZero())
		require.False(t, doc.UpdatedAt.IsZero())
		require.Nil(t, doc.CompletedAt)
		return nil
	}))
	require.Equal(t, []string{listingFirstID, listingSecondID, listingThirdID}, ids)
	sentinel := errors.New("stop reading")
	calls := 0
	require.ErrorIs(t, lister.StreamDocuments(t.Context(), func(domain.DocumentSummary) error {
		calls++
		return sentinel
	}), sentinel)
	require.Equal(t, 1, calls)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, lister.StreamDocuments(ctx, func(domain.DocumentSummary) error { return nil }), context.Canceled)
}

func TestListDocumentsPageBoundaries(t *testing.T) {
	c, lister := listingDatabase(t)
	for _, tc := range []struct {
		after string
		limit int
		ids   []string
	}{
		{"", 2, []string{listingFirstID, listingSecondID}},
		{listingSecondID, 2, []string{listingThirdID}},
		{listingFirstID, 1, []string{listingSecondID}},
		{listingThirdID, 2, []string{}},
	} {
		page, err := lister.ListDocumentsPage(t.Context(), tc.after, tc.limit)
		require.NoError(t, err)
		ids := make([]string, 0, len(page))
		for _, doc := range page {
			ids = append(ids, doc.ID)
		}
		require.Equal(t, tc.ids, ids)
	}
	completed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET status='failed',chunk_count=7,file_name='manual.pdf',file_type='pdf',s3_key='source',last_error='invalid file',completed_at=$2 WHERE id=$1`, listingSecondID, completed)
	require.NoError(t, err)
	doc, err := lister.GetDocumentSummary(t.Context(), domain.DocumentID(listingSecondID))
	require.NoError(t, err)
	require.NotNil(t, doc)
	require.Equal(t, listingSecondID, doc.ID)
	require.Equal(t, "failed", doc.Status)
	require.Equal(t, 7, doc.ChunkCount)
	require.Equal(t, "manual.pdf", *doc.FileName)
	require.Equal(t, "pdf", *doc.FileType)
	require.Equal(t, "source", *doc.S3Key)
	require.Equal(t, "invalid file", *doc.LastError)
	require.True(t, completed.Equal(*doc.CompletedAt))
	doc, err = lister.GetDocumentSummary(t.Context(), "00000000-0000-4000-8000-000000000099")
	require.NoError(t, err)
	require.Nil(t, doc)
	_, err = lister.ListDocumentsPage(t.Context(), "invalid", 1)
	require.Error(t, err)
}

func TestDocumentSummariesIncludeCollections(t *testing.T) {
	c, lister := listingDatabase(t)
	_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET collection='archive' WHERE id=$1`, listingSecondID)
	require.NoError(t, err)
	check := func(doc domain.DocumentSummary) {
		t.Helper()
		want := ""
		if doc.ID == listingSecondID {
			want = "archive"
		}
		require.Equal(t, want, doc.Collection)
	}
	require.NoError(t, lister.StreamDocuments(t.Context(), func(doc domain.DocumentSummary) error {
		check(doc)
		return nil
	}))
	page, err := lister.ListDocumentsPage(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, page, 3)
	for _, doc := range page {
		check(doc)
		summary, getErr := lister.GetDocumentSummary(t.Context(), domain.DocumentID(doc.ID))
		require.NoError(t, getErr)
		require.NotNil(t, summary)
		check(*summary)
	}
}

func TestCollectionListingAndVisibility(t *testing.T) {
	c, _ := listingDatabase(t)
	_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET collection=CASE WHEN id=$1 THEN 'other' ELSE 'archive' END,status='completed'`, listingSecondID)
	require.NoError(t, err)
	var ids []string
	require.NoError(t, c.StreamDocumentsInCollection(t.Context(), "archive", func(doc domain.DocumentSummary) error { ids = append(ids, doc.ID); return nil }))
	require.Equal(t, []string{listingFirstID, listingThirdID}, ids)
	page, err := c.ListDocumentsPageInCollection(t.Context(), listingFirstID, 1, "archive")
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, listingThirdID, page[0].ID)
	empty, err := c.ListDocumentsPageInCollection(t.Context(), "", 10, "missing")
	require.NoError(t, err)
	require.Empty(t, empty)
	visible, err := (Visibility{Pool: c.Pool, Collection: "archive"}).VisibleDocumentIDs(t.Context(), []string{listingFirstID, listingSecondID, listingThirdID})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{listingFirstID: {}, listingThirdID: {}}, visible)
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET status='processing' WHERE id=$1`, listingThirdID)
	require.NoError(t, err)
	visible, err = (Visibility{Pool: c.Pool, Collection: "archive"}).VisibleDocumentIDs(t.Context(), []string{listingFirstID, listingThirdID})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{listingFirstID: {}}, visible)
}

func TestClaimIncludesCollection(t *testing.T) {
	c, _ := listingDatabase(t)
	_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET collection='archive' WHERE id=$1`, listingFirstID)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `INSERT INTO ingest_jobs(document_id) VALUES($1)`, listingFirstID)
	require.NoError(t, err)
	job, err := c.ClaimJob(t.Context(), "collection-test", time.Minute, 3)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, "archive", job.Collection)
}

type statementRecorder struct{ statements []string }

func (r *statementRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.statements = append(r.statements, data.SQL)
	return ctx
}

func (*statementRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestDocumentMetadataProjection(t *testing.T) {
	recorder := &statementRecorder{}
	c, err := NewClient(t.Context(), startTestDatabase(t), WithQueryTracer(recorder))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	stored := []struct{ id, metadata, want, status string }{
		{"00000000-0000-4000-8000-000000000001", `{}`, `{}`, "completed"},
		{"00000000-0000-4000-8000-000000000002", `{"a":{"b":[1,{"c":null}]},"n":12345678901234567890.10}`, `{"a":{"b":[1,{"c":null}]},"n":12345678901234567890.10}`, "completed"},
		{"00000000-0000-4000-8000-000000000003", `{"persona":"José 🗂","\u540d":"<値>"}`, `{"persona":"José 🗂","名":"<値>"}`, "processing"},
		{"00000000-0000-4000-8000-000000000004", `null`, `{}`, "completed"},
		{"00000000-0000-4000-8000-000000000005", `["a"]`, `{}`, "failed"},
		{"00000000-0000-4000-8000-000000000006", `{"note":"deleting"}`, "", "deleting"},
	}
	var visible []string
	want := map[string]string{}
	for _, row := range stored {
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,collection,metadata,incarnation) VALUES($1,'private text',$2,'archive',$3::text::jsonb,$1)`, row.id, row.status, row.metadata)
		require.NoError(t, err)
		if row.status != "deleting" {
			visible = append(visible, row.id)
			want[row.id] = row.want
		}
	}
	for name, lister := range map[string]domain.DocumentLister{
		"metadata":             c.WithDocumentMetadata(),
		"incarnation_metadata": c.WithDocumentIncarnations().(domain.DocumentMetadataLister).WithDocumentMetadata(),
	} {
		t.Run(name, func(t *testing.T) {
			check := func(doc domain.DocumentSummary) {
				t.Helper()
				require.JSONEq(t, want[doc.ID], string(doc.Metadata), doc.ID)
				if name == "metadata" {
					require.Empty(t, doc.Incarnation)
				} else {
					require.Equal(t, doc.ID, doc.Incarnation)
				}
			}
			var streamed []string
			require.NoError(t, lister.StreamDocuments(t.Context(), func(doc domain.DocumentSummary) error {
				check(doc)
				streamed = append(streamed, doc.ID)
				return nil
			}))
			require.Equal(t, visible, streamed)
			collections, ok := lister.(domain.CollectionDocumentLister)
			require.True(t, ok)
			for _, collection := range []string{"", "archive"} {
				var paged []string
				after := ""
				for {
					page, pageErr := collections.ListDocumentsPageInCollection(t.Context(), after, 2, collection)
					require.NoError(t, pageErr)
					plain, plainErr := c.ListDocumentsPageInCollection(t.Context(), after, 2, collection)
					require.NoError(t, plainErr)
					require.Len(t, page, len(plain))
					for i, doc := range page {
						check(doc)
						require.Equal(t, plain[i].ID, doc.ID)
						require.Nil(t, plain[i].Metadata)
						paged = append(paged, doc.ID)
					}
					if len(page) < 2 {
						break
					}
					after = page[len(page)-1].ID
				}
				require.Equal(t, visible, paged)
			}
			for _, id := range visible {
				doc, getErr := lister.GetDocumentSummary(t.Context(), domain.DocumentID(id))
				require.NoError(t, getErr)
				require.NotNil(t, doc)
				check(*doc)
			}
			doc, getErr := lister.GetDocumentSummary(t.Context(), domain.DocumentID(stored[5].id))
			require.NoError(t, getErr)
			require.Nil(t, doc)
		})
	}

	const columns = `id::text, doc_type, collection, s3_key, status, chunk_count, file_name, file_type, created_at, updated_at, completed_at, last_error, COALESCE(index_visibility,'unknown'), index_visibility_observed_at,
	COALESCE((SELECT coverage FROM document_pdf_extractions WHERE document_id=documents.id),''), table_rows`
	// Only the read of one status joins the job, and it takes the number of attempts and a time from it.
	const ingestionColumns = `, ingest_attempts, ingest_next_attempt_at`
	const ingestionJoin = ` LEFT JOIN LATERAL (SELECT j.attempts AS ingest_attempts, CASE WHEN j.state='pending' THEN j.next_attempt_at
	WHEN j.lease_until<=clock_timestamp() THEN j.lease_until END AS ingest_next_attempt_at
		FROM ingest_jobs j WHERE j.document_id=documents.id AND documents.status='processing') ingest ON true`
	for _, tc := range []struct {
		lister  domain.DocumentLister
		columns string
	}{
		{c, columns},
		{c.WithDocumentIncarnations(), columns + `, COALESCE(incarnation,id)::text`},
	} {
		recorder.statements = nil
		require.NoError(t, tc.lister.StreamDocuments(t.Context(), func(domain.DocumentSummary) error { return nil }))
		_, err = tc.lister.ListDocumentsPage(t.Context(), "", 1)
		require.NoError(t, err)
		_, err = tc.lister.(domain.CollectionDocumentLister).ListDocumentsPageInCollection(t.Context(), "", 1, "archive")
		require.NoError(t, err)
		_, err = tc.lister.GetDocumentSummary(t.Context(), listingFirstID)
		require.NoError(t, err)
		selects := slices.DeleteFunc(recorder.statements, func(sql string) bool { return !strings.Contains(sql, "FROM documents") })
		for _, sql := range selects {
			require.NotContains(t, sql, "metadata", "metadata is read only on request")
		}
		require.Equal(t, []string{
			`SELECT ` + tc.columns + ` FROM documents WHERE status <> 'deleting' ORDER BY documents.id`,
			`SELECT ` + tc.columns + ` FROM documents WHERE status <> 'deleting' AND ($1::text = '' OR id > NULLIF($1::text, '')::uuid) ORDER BY documents.id LIMIT $2`,
			`SELECT ` + tc.columns + ` FROM documents WHERE status <> 'deleting' AND ($1::text = '' OR id > NULLIF($1::text, '')::uuid) AND collection = $3 ORDER BY documents.id LIMIT $2`,
			`SELECT ` + tc.columns + ingestionColumns + ` FROM documents` + ingestionJoin + ` WHERE id = $1 AND status <> 'deleting'`,
		}, selects, "statements without the metadata projection must not change")
	}
}

func TestMetadataPageLimit(t *testing.T) {
	c, err := NewClient(t.Context(), startTestDatabase(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	metadata := `{"note": "` + strings.Repeat("a", 100) + `"}`
	var ids []string
	for i := range 5 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,collection,metadata) VALUES($1,'private text','completed','archive',$2::text::jsonb)`, id, metadata)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	for name, selected := range map[string]domain.DocumentLister{
		"metadata":             c.WithDocumentMetadata(),
		"incarnation_metadata": c.WithDocumentIncarnations().(domain.DocumentMetadataLister).WithDocumentMetadata(),
	} {
		lister, ok := selected.(documentLister)
		require.True(t, ok)
		require.Equal(t, 8<<20, lister.metadataPageBytes)
		for _, tc := range []struct {
			bytes, limit int
			pages        []int
		}{
			{lister.metadataPageBytes, 100, []int{5, 0}},
			{lister.metadataPageBytes, 2, []int{2, 2, 1, 0}},
			{2*len(metadata) + 1, 100, []int{3, 2, 0}},
			{2 * len(metadata), 100, []int{2, 2, 1, 0}},
			{1, 100, []int{1, 1, 1, 1, 1, 0}},
		} {
			for _, collection := range []string{"", "archive"} {
				t.Run(fmt.Sprintf("%s/%d_bytes/limit_%d/collection_%q", name, tc.bytes, tc.limit, collection), func(t *testing.T) {
					lister.metadataPageBytes = tc.bytes
					var pages []int
					var walked []string
					after := ""
					for range len(ids) + 1 {
						page, pageErr := lister.ListDocumentsPageInCollection(t.Context(), after, tc.limit, collection)
						require.NoError(t, pageErr)
						pages = append(pages, len(page))
						if len(page) == 0 {
							break
						}
						for _, doc := range page {
							require.Equal(t, metadata, string(doc.Metadata))
							walked = append(walked, doc.ID)
						}
						after = page[len(page)-1].ID
					}
					require.Equal(t, tc.pages, pages)
					require.Equal(t, ids, walked, "the walk must return every document once")
				})
			}
		}
	}
}
