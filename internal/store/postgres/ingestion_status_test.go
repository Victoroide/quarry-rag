package postgres

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const ingestionCause = "dial tcp 10.1.2.3:5432: connection refused"

// ingestionOf reads the status of a document with its attempts.
func ingestionOf(t *testing.T, c *Client, id domain.DocumentID) domain.DocumentSummary {
	t.Helper()
	doc, err := c.GetDocumentSummary(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, doc)
	return *doc
}

func jobTime(t *testing.T, c *Client, id domain.DocumentID, column string) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT `+column+` FROM ingest_jobs WHERE document_id=$1`, string(id)).Scan(&at))
	return at
}

// ingestionCase is a database in which one situation of a job is built and read.
type ingestionCase struct {
	t *testing.T
	c *Client
}

func newIngestionCase(t *testing.T) ingestionCase {
	t.Helper()
	return ingestionCase{t: t, c: jobsDatabase(t)}
}

func (k ingestionCase) claim() domain.Job {
	k.t.Helper()
	job, err := k.c.ClaimJob(k.t.Context(), "worker", time.Minute, 5)
	require.NoError(k.t, err)
	require.NotNil(k.t, job)
	return *job
}

// due asserts an attempt that is due and not taken: its time is the one stored in the column and lies in the past.
func (k ingestionCase) due(id domain.DocumentID, attempt int, column string) {
	k.t.Helper()
	doc := ingestionOf(k.t, k.c, id)
	require.Equal(k.t, "processing", doc.Status)
	require.NotNil(k.t, doc.Ingestion)
	require.Equal(k.t, attempt, doc.Ingestion.Attempt)
	require.NotNil(k.t, doc.Ingestion.NextAttemptAt)
	require.WithinDuration(k.t, jobTime(k.t, k.c, id, column), *doc.Ingestion.NextAttemptAt, 0)
	require.True(k.t, doc.Ingestion.NextAttemptAt.Before(time.Now()), "a due attempt is scheduled in the past")
}

func TestIngestionStatusFollowsTheStateOfTheJob(t *testing.T) {
	t.Run("accepted and not yet claimed", func(t *testing.T) {
		k := newIngestionCase(t)
		k.due(jobsAccept(t, k.c, "accepted"), 0, "next_attempt_at")
	})

	t.Run("an attempt runs under a live lease", func(t *testing.T) {
		k := newIngestionCase(t)
		id := jobsAccept(t, k.c, "running")
		require.Equal(t, id, k.claim().Document.ID)
		require.Equal(t, &domain.DocumentIngestion{Attempt: 1}, ingestionOf(t, k.c, id).Ingestion, "no next time while an attempt runs")
	})

	t.Run("a failed attempt waits for its retry", func(t *testing.T) {
		k := newIngestionCase(t)
		id := jobsAccept(t, k.c, "retry")
		job := k.claim()
		require.NoError(t, k.c.RetryJob(t.Context(), job, 10*time.Minute, ingestionCause))
		doc := ingestionOf(t, k.c, id)
		require.Equal(t, 1, doc.Ingestion.Attempt)
		require.NotNil(t, doc.Ingestion.NextAttemptAt)
		require.WithinDuration(t, jobTime(t, k.c, id, "next_attempt_at"), *doc.Ingestion.NextAttemptAt, 0)
		require.WithinDuration(t, time.Now().Add(10*time.Minute), *doc.Ingestion.NextAttemptAt, time.Minute)
		encoded, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), ingestionCause, "the cause of the attempt stays out of the answer")

		grantExec(t, k.c, `UPDATE ingest_jobs SET next_attempt_at=now()-interval '1 minute' WHERE document_id=$1`, string(id))
		k.due(id, 1, "next_attempt_at")
		require.Equal(t, id, k.claim().Document.ID)
	})

	t.Run("a stopping server gives the document back", func(t *testing.T) {
		k := newIngestionCase(t)
		id := jobsAccept(t, k.c, "released")
		require.NoError(t, k.c.ReleaseJob(t.Context(), k.claim()))
		k.due(id, 0, "next_attempt_at")
		require.Equal(t, id, k.claim().Document.ID)
	})

	t.Run("a server stopped in the middle of an attempt", func(t *testing.T) {
		k := newIngestionCase(t)
		id := jobsAccept(t, k.c, "stopped")
		k.claim()
		grantExec(t, k.c, `UPDATE ingest_jobs SET lease_until=now()-interval '1 minute' WHERE document_id=$1`, string(id))
		k.due(id, 1, "lease_until")
		require.Equal(t, id, k.claim().Document.ID)
		require.Equal(t, &domain.DocumentIngestion{Attempt: 2}, ingestionOf(t, k.c, id).Ingestion)
	})

	t.Run("waiting for text detection that no worker here can run", func(t *testing.T) {
		k := newIngestionCase(t)
		req := jobsRequest("")
		req.Document.TextSource = "ocr_pending"
		req.Document.S3Key = new("synthetic-object")
		accepted, err := k.c.AcceptDocument(t.Context(), req)
		require.NoError(t, err)
		job, err := k.c.ClaimJob(t.Context(), "worker", time.Minute, 5)
		require.NoError(t, err)
		require.Nil(t, job, "this worker leaves the scan to one with text detection")
		k.due(accepted.DocumentID, 0, "next_attempt_at")
	})

	t.Run("a processing document without a job", func(t *testing.T) {
		k := newIngestionCase(t)
		id := uuid.NewString()
		grantExec(t, k.c, `INSERT INTO documents(id,content,status) VALUES($1,'orphan','processing')`, id)
		require.Nil(t, ingestionOf(t, k.c, domain.DocumentID(id)).Ingestion)
	})

	t.Run("a document that is not being processed has none", func(t *testing.T) {
		k := newIngestionCase(t)
		done := jobsAccept(t, k.c, "completed")
		completeJob(t, k.c, k.claim())
		failed := jobsAccept(t, k.c, "failed")
		require.NoError(t, k.c.FailJob(t.Context(), k.claim(), ingestionCause))
		for id, status := range map[domain.DocumentID]string{done: "completed", failed: "failed"} {
			// A leftover job must not make the status look unfinished.
			grantExec(t, k.c, `INSERT INTO ingest_jobs(document_id,attempts) VALUES($1,3) ON CONFLICT DO NOTHING`, string(id))
			doc := ingestionOf(t, k.c, id)
			require.Equal(t, status, doc.Status)
			require.Nil(t, doc.Ingestion, status)
		}
	})

	t.Run("listings do not read the job", func(t *testing.T) {
		k := newIngestionCase(t)
		id := jobsAccept(t, k.c, "listed")
		require.NotNil(t, ingestionOf(t, k.c, id).Ingestion)
		page, err := k.c.ListDocumentsPage(t.Context(), "", 100)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.Nil(t, page[0].Ingestion)
		require.NoError(t, k.c.StreamDocuments(t.Context(), func(doc domain.DocumentSummary) error {
			require.Nil(t, doc.Ingestion)
			return nil
		}))
	})
}

func TestIngestionStatusAndAttemptsAreReadInOneSnapshot(t *testing.T) {
	c := jobsDatabase(t)
	const documents = 30
	ids := make(chan domain.DocumentID, documents)
	var finished atomic.Bool
	var processing, completed atomic.Int64
	var readers sync.WaitGroup
	check := func(id domain.DocumentID) {
		doc, err := c.GetDocumentSummary(t.Context(), id)
		if !assertNoError(t, err) {
			return
		}
		switch doc.Status {
		case "processing":
			processing.Add(1)
			if doc.Ingestion == nil || doc.Ingestion.Attempt < 0 || doc.Ingestion.Attempt > 2 {
				t.Errorf("a processing document shows %+v", doc.Ingestion)
			}
		case "completed":
			completed.Add(1)
			if doc.Ingestion != nil {
				t.Errorf("a completed document shows %+v", doc.Ingestion)
			}
		default:
			t.Errorf("unexpected status %q", doc.Status)
		}
	}
	for range 3 {
		readers.Go(func() {
			var seen []domain.DocumentID
			for !finished.Load() || len(ids) > 0 {
				select {
				case id := <-ids:
					seen = append(seen, id)
				default:
				}
				for _, id := range seen {
					check(id)
				}
			}
		})
	}
	// The statuses and the jobs of each document change in the same transactions as in the service.
	for range documents {
		id := jobsAccept(t, c, "snapshot "+uuid.NewString())
		ids <- id
		first, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
		require.NoError(t, err)
		require.NotNil(t, first)
		require.NoError(t, c.RetryJob(t.Context(), *first, 0, "retry"))
		second, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
		require.NoError(t, err)
		require.NotNil(t, second)
		completeJob(t, c, *second)
	}
	finished.Store(true)
	readers.Wait()
	require.Positive(t, processing.Load())
	require.Positive(t, completed.Load())
}

func assertNoError(t *testing.T, err error) bool {
	t.Helper()
	if err != nil {
		t.Errorf("read status: %v", err)
		return false
	}
	return true
}

func TestScopedIngestionStatusNeedsNoNewPrivilegeAndNoMoreVisibility(t *testing.T) {
	databaseURL := startTestDatabase(t)
	admin := migrationTestClient(t, databaseURL)
	applyMigrationPrefix(t, admin, 54)
	roles := newGrantRoles(t, databaseURL, servingRoles...)
	grantExec(t, admin, roles.sql(`CREATE ROLE {quarry_service}; CREATE ROLE {quarry_operator}; CREATE ROLE {quarry_auditor}`))
	// The privileges of an installation that ran the previous release.
	grantExec(t, admin, publishedServingSQL(t, roles, "grant-catalog.md", "GRANT USAGE ON SCHEMA public"))
	require.NoError(t, admin.RunMigrations(t.Context()))
	f := provisionOwnedFixture(t, admin)
	service := grantRoleClient(t, databaseURL, "SET SESSION AUTHORIZATION "+pgx.Identifier{roles.name("quarry_service")}.Sanitize())
	setRules(service, map[extractor.FileType]int{"": 1})
	_, err := admin.ActivateDeletion(t.Context())
	require.NoError(t, err)

	req := ownedRequest(f.owner, "", "owner document")
	req.SupportsScopedVectors = true
	accepted, err := service.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	id := req.Document.ID

	lister := service
	read := func(principal domain.Principal) domain.ScopedDocumentSummary {
		t.Helper()
		summary, readErr := lister.GetScopedDocumentSummary(t.Context(), principal, id, false)
		require.NoError(t, readErr)
		return summary
	}
	summary := read(f.owner)
	require.NotNil(t, summary.Document)
	require.Equal(t, "processing", summary.Document.Status)
	require.NotNil(t, summary.Document.Ingestion)
	require.Zero(t, summary.Document.Ingestion.Attempt)
	require.NotNil(t, summary.Document.Ingestion.NextAttemptAt)
	require.Nil(t, read(f.outsider).Document, "who does not see the status does not see the attempts")

	job := claimAnyJob(t, service)
	require.NoError(t, service.RetryJob(t.Context(), job, time.Hour, ingestionCause))
	retried := read(f.owner).Document
	require.Equal(t, 1, retried.Ingestion.Attempt)
	require.WithinDuration(t, time.Now().Add(time.Hour), *retried.Ingestion.NextAttemptAt, time.Minute)
	encoded, err := json.Marshal(retried)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), ingestionCause)

	page, err := lister.ListScopedDocumentsPage(t.Context(), f.owner, "", 10, "", false)
	require.NoError(t, err)
	require.Len(t, page.Documents, 1)
	require.Nil(t, page.Documents[0].Ingestion, "a listing does not read the attempts")

	grantExec(t, admin, `UPDATE ingest_jobs SET next_attempt_at=now() WHERE document_id=$1`, string(id))
	completeJob(t, service, claimAnyJob(t, service))
	done := read(f.owner).Document
	require.Equal(t, "completed", done.Status)
	require.Nil(t, done.Ingestion)
}
