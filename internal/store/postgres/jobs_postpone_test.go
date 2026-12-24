package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func jobAttempts(t *testing.T, c *Client, id domain.DocumentID) (attempts int) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT attempts FROM ingest_jobs WHERE document_id=$1`, string(id)).Scan(&attempts))
	return attempts
}

func makeDue(t *testing.T, c *Client, id domain.DocumentID) {
	t.Helper()
	// Both times move, as they do when the clock passes the wait.
	_, err := c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET updated_at=updated_at-(next_attempt_at-now()),next_attempt_at=now() WHERE document_id=$1`, string(id))
	require.NoError(t, err)
}

func TestPostponeJob(t *testing.T) {
	parallelDatabaseTest(t)
	k := newIngestionCase(t)
	id := jobsAccept(t, k.c, "postponed")
	job := k.claim()
	require.Equal(t, 1, job.Attempts)
	require.Zero(t, job.LastWait.Truncate(time.Millisecond), "nothing was waited for before the first attempt")

	wait := 5 * time.Second
	for range 8 {
		require.NoError(t, k.c.PostponeJob(t.Context(), job, wait, "connection refused"))
		require.Zero(t, jobAttempts(t, k.c, id), "the attempt does not count")
		doc := ingestionOf(t, k.c, id)
		require.Equal(t, "processing", doc.Status)
		require.Equal(t, 0, doc.Ingestion.Attempt)
		require.WithinDuration(t, jobTime(t, k.c, id, "next_attempt_at"), *doc.Ingestion.NextAttemptAt, 0, "the status shows the next attempt")
		var state string
		var owner, token *string
		require.NoError(t, k.c.Pool.QueryRow(t.Context(), `SELECT state,lease_owner,lease_token::text FROM ingest_jobs WHERE document_id=$1`, string(id)).Scan(&state, &owner, &token))
		require.Equal(t, "pending", state)
		require.Nil(t, owner)
		require.Nil(t, token, "a document that waits holds no claim")
		early, err := k.c.ClaimJob(t.Context(), "early", time.Minute, 5)
		require.NoError(t, err)
		require.Nil(t, early)

		makeDue(t, k.c, id)
		job = k.claim()
		require.InDelta(t, wait.Seconds(), job.LastWait.Seconds(), 0.5, "the next claim knows the wait")
		wait *= 2
	}
	require.ErrorIs(t, k.c.PostponeJob(t.Context(), domain.Job{Document: job.Document, Incarnation: job.Incarnation, Attempts: job.Attempts, LeaseOwner: "worker", LeaseToken: "00000000-0000-0000-0000-000000000000"}, wait, "x"), domain.ErrJobNotOwned)

	// The process dies in the middle of an attempt, which must count.
	_, err := k.c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET lease_until=now()-interval '1 second'`)
	require.NoError(t, err)
	job = k.claim()
	require.Equal(t, 2, job.Attempts)
	require.Zero(t, job.LastWait)
}

func TestClaimJobInScope(t *testing.T) {
	parallelDatabaseTest(t)
	k := newIngestionCase(t)
	accept := func(request domain.AcceptRequest) domain.DocumentID {
		result, err := k.c.AcceptDocument(t.Context(), request)
		require.NoError(t, err)
		return result.DocumentID
	}
	readPDF := accept(layoutPDFRequest("scope", "read"))
	job, err := claimLayoutForCorpusTest(t.Context(), k.c, "reader", 5)
	require.NoError(t, err)
	storeLayoutCheckpoint(t.Context(), t, k.c, job, domain.PDFComplete)
	require.NoError(t, k.c.PostponeJob(t.Context(), *job, 0, "connection refused"))
	scan, key := jobsRequest(""), "synthetic-object"
	scan.Document.TextSource, scan.Document.S3Key, scan.Fingerprint = "ocr_pending", &key, "scan"
	ids := map[string]domain.DocumentID{"text": jobsAccept(t, k.c, "text"), "scan": accept(scan), "PDF": accept(layoutPDFRequest("scope", "new")), "PDF with text": readPDF}

	all := func(scope domain.ClaimScope) (claimed []domain.DocumentID) {
		var jobs []domain.Job
		for {
			next, claimErr := k.c.ClaimJobInScope(t.Context(), "scope", time.Minute, 5, "", true, true, true, scope)
			require.NoError(t, claimErr)
			if next == nil {
				break
			}
			jobs, claimed = append(jobs, *next), append(claimed, next.Document.ID)
		}
		for _, next := range jobs {
			require.NoError(t, k.c.ReleaseJob(t.Context(), next))
		}
		return claimed
	}
	withText := []domain.DocumentID{ids["text"], ids["PDF with text"]}
	withoutText := []domain.DocumentID{ids["scan"], ids["PDF"]}
	const day = 24 * time.Hour
	require.ElementsMatch(t, withText, all(domain.ClaimScope{Text: true, MinAge: day}))
	require.ElementsMatch(t, withoutText, all(domain.ClaimScope{Detection: true, MinAge: day}))
	require.Len(t, all(domain.ClaimScope{Text: true, Detection: true, MinAge: day}), 4)
	require.Empty(t, all(domain.ClaimScope{MinAge: day}))

	_, err = k.c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET created_at=created_at-interval '25 hours' WHERE document_id=ANY($1::uuid[])`, []string{string(ids["text"]), string(ids["scan"])})
	require.NoError(t, err)
	require.ElementsMatch(t, []domain.DocumentID{ids["text"], ids["scan"]}, all(domain.ClaimScope{MinAge: day}), "they waited longer than the limit")
	require.ElementsMatch(t, append(withText, ids["scan"]), all(domain.ClaimScope{Text: true, MinAge: day}))
	aged, err := k.c.ClaimJobInScope(t.Context(), "scope", time.Minute, 5, "", true, true, true, domain.ClaimScope{MinAge: day})
	require.NoError(t, err)
	require.InDelta(t, 25*time.Hour.Seconds(), aged.Age.Seconds(), 60)
}

func TestAWaitingDocumentDoesNotBlock(t *testing.T) {
	parallelDatabaseTest(t)
	k := newIngestionCase(t)
	id := jobsAccept(t, k.c, "waiting")
	require.NoError(t, k.c.PostponeJob(t.Context(), k.claim(), 5*time.Minute, "connection refused"))

	var running bool
	require.NoError(t, k.c.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM ingest_jobs WHERE state='running') OR
		EXISTS (SELECT 1 FROM documents WHERE vector_mutation_pending OR vector_mutation_until IS NOT NULL OR vector_mutation_uncertain)`).Scan(&running))
	require.False(t, running, "no claim and no vector request stays open")

	// The queue is full at its limit, as with any other waiting documents.
	request := jobsRequest("another")
	request.MaxPending = 1
	result, err := k.c.AcceptDocument(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptQueueFull, result.Outcome)
	request.MaxPending = 2
	result, err = k.c.AcceptDocument(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, result.Outcome)

	same := jobsRequest("waiting")
	result, err = k.c.AcceptDocument(t.Context(), same)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptInProgress, result.Outcome)
	require.Equal(t, id, result.DocumentID)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, k.c.FreezeWriters(ctx, LegacyGeneration), "a freeze does not wait for the document")
	makeDue(t, k.c, id)
	job, err := k.c.ClaimJob(t.Context(), "frozen", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, job, "a document that waited is not claimed during a freeze")
	require.NoError(t, k.c.ThawWriters(t.Context()))
	require.NoError(t, k.c.DeleteDocument(t.Context(), id))
	var jobs int
	require.NoError(t, k.c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM ingest_jobs WHERE document_id=$1`, string(id)).Scan(&jobs))
	require.Zero(t, jobs)
}
