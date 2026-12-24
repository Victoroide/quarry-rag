package postgres

import (
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// setRules makes the client act as a release whose rules have one number for each type.
func setRules(c *Client, versions map[extractor.FileType]int) {
	c.rules = func(ft extractor.FileType) extractor.Rules {
		return extractor.Rules{Version: versions[ft], Text: versions[ft]}
	}
}

func extractionVersions(t *testing.T, c *Client, id domain.DocumentID) (text, document *int) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT text_extraction_version,extraction_version FROM documents WHERE id=$1`,
		string(id)).Scan(&text, &document))
	return text, document
}

func claimAnyJob(t *testing.T, c *Client) domain.Job {
	t.Helper()
	job, err := c.ClaimPDFJobForFixtureStore(t.Context(), "worker", time.Minute, 5, "pgvector://fixture")
	require.NoError(t, err)
	require.NotNil(t, job)
	return *job
}

// startPDFJob opens the detection window of a claimed mixed PDF job.
func startPDFJob(t *testing.T, c *Client, job domain.Job) {
	t.Helper()
	window, err := c.BeginPDFOCR(t.Context(), job)
	require.NoError(t, err)
	require.NoError(t, c.RecordPDFOCRStart(t.Context(), job, window.ID))
}

func completeJob(t *testing.T, c *Client, job domain.Job) {
	t.Helper()
	ok, err := c.CompleteJob(t.Context(), job, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)
}

func fileRequest(ft extractor.FileType, content string) domain.AcceptRequest {
	req := jobsRequest(content)
	req.Document.FileType = new(string(ft))
	return req
}

func TestEveryIngestionPathRecordsTheExtractionRules(t *testing.T) {
	owned := newOwnedFixture(t)
	c := owned.c
	setRules(c, map[extractor.FileType]int{"": 3, extractor.FileTypeText: 3, extractor.FileTypePDF: 4, extractor.FileTypeDOCX: 5, extractor.FileTypeDOC: 6})

	key := uuid.NewString() + "/scan.pdf"
	scan := fileRequest(extractor.FileTypePDF, "")
	scan.Document.S3Key, scan.Document.TextSource, scan.Fingerprint = &key, "ocr_pending", "scan"
	mixed := mixedPDFRequest()
	mixed.Document.FileType = new(string(extractor.FileTypePDF))
	ownedFile := ownedRequest(owned.owner, "team", "owned text")
	ownedFile.Document.FileType = new(string(extractor.FileTypeDOC))
	for _, tc := range []struct {
		name string
		req  domain.AcceptRequest
		ocr  func(*testing.T, domain.Job)
		want int
	}{
		{"JSON text", jobsRequest("text without a file"), nil, 3},
		{"text file", fileRequest(extractor.FileTypeText, "text of a file"), nil, 3},
		{"DOCX", fileRequest(extractor.FileTypeDOCX, "text of a word file"), nil, 5},
		{"owned document", ownedFile, nil, 6},
		{"evaluation fixture", fixtureRequest(fixtureShapedID(), uuid.NewString(), "pgvector://fixture"), nil, 3},
		{"scan", scan, func(t *testing.T, job domain.Job) {
			require.NoError(t, c.StoreOCRText(t.Context(), job, "detected text"))
		}, 4},
		{"mixed PDF", mixed, func(t *testing.T, job domain.Job) {
			startPDFJob(t, c, job)
			require.NoError(t, c.StorePDFOCR(t.Context(), job, domain.PDFResult{Text: "Recovered line\n\nRepeated archive header", Coverage: domain.PDFComplete, Pages: []domain.PDFPageResult{
				{Number: 1, Source: "ocr", State: "text"}, {Number: 2, Source: "parser", State: "text"},
			}}))
		}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accepted, err := c.AcceptDocument(t.Context(), tc.req)
			require.NoError(t, err)
			require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
			text, document := extractionVersions(t, c, accepted.DocumentID)
			require.Nil(t, document, "the number needs the chunks too")
			job := claimAnyJob(t, c)
			require.Equal(t, accepted.DocumentID, job.Document.ID)
			if tc.ocr != nil {
				require.Nil(t, text, "the text is not known yet")
				tc.ocr(t, job)
				text, _ = extractionVersions(t, c, accepted.DocumentID)
			}
			require.Equal(t, &tc.want, text)
			completeJob(t, c, job)
			_, document = extractionVersions(t, c, accepted.DocumentID)
			require.Equal(t, &tc.want, document)
		})
	}
}

func TestDocumentOfTwoReleasesHasTheLowerExtractionVersion(t *testing.T) {
	c := jobsDatabase(t)
	one, two := map[extractor.FileType]int{"": 1}, map[extractor.FileType]int{"": 2}
	for _, tc := range []struct {
		name           string
		server, worker map[extractor.FileType]int
		want           *int
	}{
		{"older server", one, two, new(1)},
		{"older worker", two, one, new(1)},
		{"server without numbers", nil, two, nil},
		{"worker without numbers", two, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRules(c, tc.server)
			id := jobsAccept(t, c, tc.name)
			if tc.server == nil {
				// Its INSERT names no version column.
				grantExec(t, c, `UPDATE documents SET text_extraction_version=NULL WHERE id=$1`, string(id))
			}
			job := claimAnyJob(t, c)
			if tc.worker == nil {
				grantExec(t, c, `UPDATE documents SET status='completed',chunk_count=0,completed_at=NOW() WHERE id=$1`, string(id))
				grantExec(t, c, `DELETE FROM ingest_jobs WHERE document_id=$1`, string(id))
			} else {
				setRules(c, tc.worker)
				completeJob(t, c, job)
			}
			_, document := extractionVersions(t, c, id)
			require.Equal(t, tc.want, document)
		})
	}
}

// TestDetectionKeepsTheVersionOfTheEmbeddedPages has one release read the embedded
// text of a mixed PDF and another one join it with the detected text.
func TestDetectionKeepsTheVersionOfTheEmbeddedPages(t *testing.T) {
	c := jobsDatabase(t)
	for _, tc := range []struct {
		name           string
		server, worker int
		want           *int
	}{
		{"older server", 1, 2, new(1)},
		{"older worker", 2, 1, new(1)},
		{"server without numbers", 0, 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRules(c, map[extractor.FileType]int{extractor.FileTypePDF: tc.server})
			req := mixedPDFRequest()
			req.Document.FileType = new(string(extractor.FileTypePDF))
			req.Fingerprint = tc.name
			accepted, err := c.AcceptDocument(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
			if tc.server == 0 {
				// Its INSERT names no version column.
				grantExec(t, c, `UPDATE document_pdf_extractions SET manifest_extraction_version=NULL WHERE document_id=$1`, string(accepted.DocumentID))
			}
			setRules(c, map[extractor.FileType]int{extractor.FileTypePDF: tc.worker})
			job := claimAnyJob(t, c)
			startPDFJob(t, c, job)
			require.NoError(t, c.StorePDFOCR(t.Context(), job, domain.PDFResult{Text: "Recovered line\n\nRepeated archive header", Coverage: domain.PDFComplete, Pages: []domain.PDFPageResult{
				{Number: 1, Source: "ocr", State: "text"}, {Number: 2, Source: "parser", State: "text"},
			}}))
			completeJob(t, c, job)
			text, document := extractionVersions(t, c, accepted.DocumentID)
			require.Equal(t, tc.want, text)
			require.Equal(t, tc.want, document)
		})
	}
}

func TestReplacedTextLosesItsExtractionVersion(t *testing.T) {
	c := jobsDatabase(t)
	setRules(c, map[extractor.FileType]int{"": 2})
	id := jobsAccept(t, c, "first text")
	const older = `UPDATE documents SET content=$2,content_preview=$2,text_source='ocr' WHERE id=$1`

	grantExec(t, c, older, string(id), "first text")
	text, _ := extractionVersions(t, c, id)
	require.Equal(t, new(2), text, "the same text keeps its number")

	grantExec(t, c, older, string(id), "text of an older worker")
	text, _ = extractionVersions(t, c, id)
	require.Nil(t, text)
	completeJob(t, c, claimAnyJob(t, c))
	_, document := extractionVersions(t, c, id)
	require.Nil(t, document)
}

func TestRequeuedPDFLosesItsExtractionVersion(t *testing.T) {
	c := jobsDatabase(t)
	req := mixedPDFRequest()
	accepted, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	job := claimAnyJob(t, c)
	startPDFJob(t, c, job)
	require.NoError(t, c.StorePDFOCR(t.Context(), job, domain.PDFResult{Text: "Recovered line", Coverage: domain.PDFPartial, Pages: []domain.PDFPageResult{
		{Number: 1, Source: "ocr", State: "text"}, {Number: 2, State: "failed"},
	}}))
	text, _ := extractionVersions(t, c, accepted.DocumentID)
	require.NotNil(t, text)
	grantExec(t, c, `DELETE FROM ingest_jobs`)
	tx, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, requeuePDF(t.Context(), tx, string(accepted.DocumentID), domain.MixedPDFProfile, false))
	require.NoError(t, tx.Commit(t.Context()))
	text, document := extractionVersions(t, c, accepted.DocumentID)
	require.Nil(t, text)
	require.Nil(t, document)
}

func TestExtractionVersionMigrationKeepsRowsAndOlderWriters(t *testing.T) {
	c := migrationTestClient(t, startTestDatabase(t))
	applyMigrationPrefix(t, c, 54)
	const older = `INSERT INTO documents(id,content,status) VALUES($1,'stored text','completed')`
	first, second, third := uuid.NewString(), uuid.NewString(), uuid.NewString()
	grantExec(t, c, older, first)
	storage := func() (node uint32) {
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT relfilenode FROM pg_class WHERE oid='documents'::regclass`).Scan(&node))
		return node
	}
	before := storage()

	// A writer holds the table while the migration waits for it.
	writer, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = writer.Rollback(t.Context()) }()
	_, err = writer.Exec(t.Context(), older, second)
	require.NoError(t, err)
	migrated := make(chan error, 1)
	go func() { migrated <- c.RunMigrations(t.Context()) }()
	require.Eventually(t, func() bool {
		var waiting bool
		return c.Pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND relation='documents'::regclass)`).Scan(&waiting) == nil && waiting
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, writer.Commit(t.Context()))
	require.NoError(t, <-migrated)

	require.Equal(t, before, storage(), "the table was rewritten")
	grantExec(t, c, older, third)
	for _, id := range []string{first, second, third} {
		text, document := extractionVersions(t, c, domain.DocumentID(id))
		require.Nil(t, text)
		require.Nil(t, document)
	}
}
