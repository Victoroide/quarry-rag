package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func jobsDatabase(t *testing.T, opts ...Option) *Client {
	t.Helper()
	c, err := NewClient(t.Context(), startTestDatabase(t), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	return c
}
func jobsRequest(content string) domain.AcceptRequest {
	return domain.AcceptRequest{Document: domain.Document{ID: domain.DocumentID(uuid.NewString()), Content: content}, Fingerprint: chunker.Fingerprint(content), MaxPending: 1000}
}
func jobsAccept(t *testing.T, c *Client, content string) domain.DocumentID {
	t.Helper()
	r, err := c.AcceptDocument(t.Context(), jobsRequest(content))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, r.Outcome)
	return r.DocumentID
}

func TestAcceptCollectionIdentity(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	req := jobsRequest("shared collection content")
	req.Collection = "a"
	req.Fingerprint = chunker.ScopedFingerprint(req.Collection, req.Document.Content)
	a, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, a.Outcome)
	req.Document.ID = domain.DocumentID(uuid.NewString())
	again, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptInProgress, again.Outcome)
	require.Equal(t, a.DocumentID, again.DocumentID)
	job, err := c.ClaimJob(t.Context(), "collection", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, req.Fingerprint, job.Document.Fingerprint)
	ok, err := c.CompleteJob(t.Context(), *job, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)
	again, err = c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, again.Outcome)
	require.Equal(t, a.DocumentID, again.DocumentID)
	req.Collection = "b"
	req.Fingerprint = chunker.ScopedFingerprint(req.Collection, req.Document.Content)
	b, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, b.Outcome)
	require.NotEqual(t, a.DocumentID, b.DocumentID)
	for id, collection := range map[domain.DocumentID]string{a.DocumentID: "a", b.DocumentID: "b"} {
		var stored, fingerprint string
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT collection,fingerprint FROM documents WHERE id=$1`, string(id)).Scan(&stored, &fingerprint))
		require.Equal(t, collection, stored)
		mappedID, exists, lookupErr := c.CheckFingerprint(t.Context(), fingerprint)
		require.NoError(t, lookupErr)
		require.True(t, exists)
		require.Equal(t, id, mappedID)
	}
}

func TestAcceptCallerIDConflictsAcrossCollections(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	for _, collection := range []string{"", "a"} {
		req := jobsRequest("caller collection content")
		req.CallerSupplied = true
		req.Collection = collection
		req.Fingerprint = chunker.ScopedFingerprint(collection, req.Document.Content)
		first, err := c.AcceptDocument(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, first.Outcome)
		req.Collection = "b"
		req.Fingerprint = chunker.ScopedFingerprint("b", req.Document.Content)
		conflict, err := c.AcceptDocument(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptConflict, conflict.Outcome)
		require.Equal(t, first.DocumentID, conflict.DocumentID)
	}
}
func TestAcceptIsAtomicUnderConcurrency(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	var wg sync.WaitGroup
	ids := make(chan domain.DocumentID, 20)
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			r, err := c.AcceptDocument(t.Context(), jobsRequest("identical content"))
			ids <- r.DocumentID
			errs <- err
		})
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var id domain.DocumentID
	for got := range ids {
		if id == "" {
			id = got
		}
		require.Equal(t, id, got)
	}
	var docs, jobs int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM documents),(SELECT count(*) FROM ingest_jobs)`).Scan(&docs, &jobs))
	require.Equal(t, 1, docs)
	require.Equal(t, 1, jobs)
}

func TestPrivateIdentitySurvivesPolicySwitchAndLeaseReclaim(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	const content = "private report"
	req := jobsRequest(content)
	req.CallerSupplied = true
	req.Collection = "archive"
	req.Fingerprint = chunker.ScopedFingerprint(req.Collection, content)
	req.ContentDedup = domain.ContentDedupOff
	private, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, private.Outcome)

	job, err := c.ClaimJob(ctx, "first", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, private.DocumentID, job.Document.ID)
	require.NotEqual(t, req.Fingerprint, job.Document.Fingerprint)

	// Simulate switching policy before the first attempt expires.
	req.ContentDedup = domain.ContentDedupCollection
	inFlight, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptInProgress, inFlight.Outcome)
	require.Equal(t, private.DocumentID, inFlight.DocumentID)
	_, exists, err := c.CheckFingerprint(ctx, req.Fingerprint)
	require.NoError(t, err)
	require.False(t, exists)
	require.Error(t, c.StoreFingerprint(ctx, req.Fingerprint, string(private.DocumentID)))

	_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=NOW()-interval '1 second' WHERE document_id=$1`, private.DocumentID)
	require.NoError(t, err)
	next, err := c.ClaimJob(ctx, "second", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, private.DocumentID, next.Document.ID)
	require.Equal(t, 2, next.Attempts)
	done, err := c.CompleteJob(ctx, *job, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.False(t, done)
	done, err = c.CompleteJob(ctx, *next, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	_, exists, err = c.CheckFingerprint(ctx, req.Fingerprint)
	require.NoError(t, err)
	require.False(t, exists)

	same, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, same.Outcome)
	require.Equal(t, private.DocumentID, same.DocumentID)
	req.CallerSupplied = false
	req.Document.ID = domain.DocumentID(uuid.NewString())
	public, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, public.Outcome)
	require.NotEqual(t, private.DocumentID, public.DocumentID)
	mapped, exists, err := c.CheckFingerprint(ctx, req.Fingerprint)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, public.DocumentID, mapped)

	req.ContentDedup = domain.ContentDedupOff
	req.Document.ID = domain.DocumentID(uuid.NewString())
	another, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, another.Outcome)
	require.NotEqual(t, public.DocumentID, another.DocumentID)
	var policy, fingerprint string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT content_dedup,fingerprint FROM documents WHERE id=$1`, another.DocumentID).Scan(&policy, &fingerprint))
	require.Equal(t, string(domain.ContentDedupOff), policy)
	require.NotEqual(t, job.Document.Fingerprint, fingerprint)
	mapped, exists, err = c.CheckFingerprint(ctx, req.Fingerprint)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, public.DocumentID, mapped)
}
func TestAcceptCallerIDConflict(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	req := jobsRequest("original")
	req.CallerSupplied = true
	a, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	req.Document.Content = "different"
	req.Fingerprint = chunker.Fingerprint("different")
	b, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptConflict, b.Outcome)
	req = jobsRequest("original")
	req.CallerSupplied = true
	b, err = c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, b.Outcome)
	require.NotEqual(t, a.DocumentID, b.DocumentID)
}
func TestAcceptRequeuesFailedDuplicate(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "retry content")
	job, err := c.ClaimJob(t.Context(), "first", time.Minute, 5)
	require.NoError(t, err)
	require.NoError(t, c.FailJob(t.Context(), *job, "failed"))
	r, err := c.AcceptDocument(t.Context(), jobsRequest("retry content"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptRequeued, r.Outcome)
	require.Equal(t, id, r.DocumentID)
	job, err = c.ClaimJob(t.Context(), "next", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, 1, job.Attempts)
}

func TestFailedDuplicateRespectsQueueLimit(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	req := jobsRequest("failed at capacity")
	req.CallerSupplied = true
	req.MaxPending = 1
	accepted, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	failed, err := c.ClaimJob(t.Context(), "first", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, failed)
	require.NoError(t, c.FailJob(t.Context(), *failed, "terminal failure"))
	jobsAccept(t, c, "occupies the queue")

	denied, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptQueueFull, denied.Outcome)
	var status string
	var pending int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT status,(SELECT count(*) FROM ingest_jobs) FROM documents WHERE id=$1`, req.Document.ID).Scan(&status, &pending))
	require.Equal(t, "failed", status)
	require.Equal(t, 1, pending)
}
func TestAcceptQueueFull(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "one")
	req := jobsRequest("two")
	req.MaxPending = 1
	r, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptQueueFull, r.Outcome)
	var count int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM documents`).Scan(&count))
	require.Equal(t, 1, count)
}
func TestClaimSkipsLockedJobs(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	first := jobsAccept(t, c, "first")
	second := jobsAccept(t, c, "second")
	tx, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), `SELECT 1 FROM ingest_jobs WHERE document_id=$1 FOR UPDATE`, string(first))
	require.NoError(t, err)
	job, err := c.ClaimJob(t.Context(), "owner", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, second, job.Document.ID)
}

// A claim that a stop cuts is rolled back by PostgreSQL a moment later. Until then its job is locked.
func TestJobOfACutClaimIsFreeAfterItsRollback(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "cut")
	cut, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer rollbackIngestTx(t.Context(), cut)
	_, err = cut.Exec(t.Context(), `UPDATE ingest_jobs SET state='running',lease_owner='cut',lease_token=gen_random_uuid(),
		lease_until=clock_timestamp()+interval '1 minute',attempts=attempts+1 WHERE document_id=$1`, string(id))
	require.NoError(t, err)
	job, err := c.ClaimJob(t.Context(), "replacement", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, job)

	require.NoError(t, cut.Rollback(t.Context()))
	job, err = c.ClaimJob(t.Context(), "replacement", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, id, job.Document.ID)
	require.Equal(t, 1, job.Attempts)
}
func TestExpiredLeaseIsReclaimed(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "expired")
	job, err := c.ClaimJob(t.Context(), "old", time.Minute, 5)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET lease_until=NOW()-interval '1 second'`)
	require.NoError(t, err)
	next, err := c.ClaimJob(t.Context(), "new", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, job.Document.ID, next.Document.ID)
	require.Equal(t, 2, next.Attempts)
	ok, err := c.HeartbeatJob(t.Context(), *job, time.Minute)
	require.NoError(t, err)
	require.False(t, ok)
	require.ErrorIs(t, c.FailJob(t.Context(), *job, "stale"), domain.ErrJobNotOwned)
	var count int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM ingest_jobs`).Scan(&count))
	require.Equal(t, 1, count)
}
func TestCompleteRequiresLeaseAndProcessingStatus(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "completion")
	job, err := c.ClaimJob(t.Context(), "owner", time.Minute, 5)
	require.NoError(t, err)
	chunks := []domain.Chunk{{ID: domain.ChunkID(uuid.NewString()), DocumentID: id, Text: "completion", TokenCount: 1}}
	stale := *job
	stale.LeaseOwner = "stale"
	ok, err := c.CompleteJob(t.Context(), stale, chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.False(t, ok)
	var state string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT status FROM documents WHERE id=$1`, string(id)).Scan(&state))
	require.Equal(t, "processing", state)
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET status='failed' WHERE id=$1`, string(id))
	require.NoError(t, err)
	ok, err = c.CompleteJob(t.Context(), *job, chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.False(t, ok)
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET status='processing' WHERE id=$1`, string(id))
	require.NoError(t, err)
	ok, err = c.CompleteJob(t.Context(), *job, chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)
	var count int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM chunks WHERE document_id=$1`, string(id)).Scan(&count))
	require.Equal(t, 1, count)
	duplicate, err := c.AcceptDocument(t.Context(), jobsRequest("completion"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, duplicate.Outcome)
}
func TestReleaseMakesJobClaimable(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "release")
	job, err := c.ClaimJob(t.Context(), "one", time.Minute, 5)
	require.NoError(t, err)
	require.NoError(t, c.ReleaseJob(t.Context(), *job))
	next, err := c.ClaimJob(t.Context(), "two", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, 1, next.Attempts)
}
func TestClaimFailsJobsBeyondMaxAttempts(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "exhausted")
	_, err := c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET attempts=5`)
	require.NoError(t, err)
	job, err := c.ClaimJob(t.Context(), "one", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, job)
	var state, message string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT status,last_error FROM documents WHERE id=$1`, string(id)).Scan(&state, &message))
	require.Equal(t, "failed", state)
	require.Equal(t, "exceeded maximum attempts", message)
}
func TestLegacyProcessingRowsAreRequeued(t *testing.T) {
	parallelDatabaseTest(t)
	c, err := NewClient(t.Context(), startTestDatabase(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	files, err := loadMigrations(migrationFiles)
	require.NoError(t, err)
	for _, f := range files {
		if f.version < 6 {
			_, err = c.Pool.Exec(t.Context(), f.sql)
			require.NoError(t, err)
		}
	}
	ids := []string{uuid.NewString(), uuid.NewString()}
	for i, id := range ids {
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content) VALUES ($1,$2)`, id, fmt.Sprint("legacy ", i))
		require.NoError(t, err)
	}
	_, err = c.Pool.Exec(t.Context(), `INSERT INTO document_fingerprints(fingerprint,document_id) VALUES ('legacy',$1)`, ids[0])
	require.NoError(t, err)
	require.NoError(t, c.RunMigrations(t.Context()))
	var state, policy string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT status,content_dedup FROM documents WHERE id=$1`, ids[0]).Scan(&state, &policy))
	require.Equal(t, "completed", state)
	require.Equal(t, string(domain.ContentDedupCollection), policy)
	mapped, exists, err := c.CheckFingerprint(t.Context(), "legacy")
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, domain.DocumentID(ids[0]), mapped)
	job, err := c.ClaimJob(t.Context(), "owner", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, domain.DocumentID(ids[1]), job.Document.ID)
	ok, err := c.CompleteJob(t.Context(), *job, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)
	_, exists, err = c.CheckFingerprint(t.Context(), chunker.Fingerprint("legacy 1"))
	require.NoError(t, err)
	require.True(t, exists)
}

func TestConcurrentDuplicateAtQueueCapacity(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	lock, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = lock.Rollback(t.Context()) }()
	_, err = lock.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock)
	require.NoError(t, err)
	results := make(chan domain.AcceptResult, 2)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			req := jobsRequest("duplicate at capacity")
			req.MaxPending = 1
			r, acceptErr := c.AcceptDocument(t.Context(), req)
			results <- r
			errs <- acceptErr
		}()
	}
	require.Eventually(t, func() bool {
		var count int
		queryErr := c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&count)
		return queryErr == nil && count >= 2
	}, time.Second, time.Millisecond)
	require.NoError(t, lock.Commit(t.Context()))
	first, second := <-results, <-results
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	require.Equal(t, first.DocumentID, second.DocumentID)
	require.ElementsMatch(t, []domain.AcceptOutcome{domain.AcceptAccepted, domain.AcceptInProgress}, []domain.AcceptOutcome{first.Outcome, second.Outcome})
}

func TestRetryRecordsErrorAndDefersClaim(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "retry later")
	j, err := c.ClaimJob(t.Context(), "owner", time.Minute, 5)
	require.NoError(t, err)
	require.NoError(t, c.RetryJob(t.Context(), *j, time.Minute, "temporary failure"))
	next, err := c.ClaimJob(t.Context(), "other", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, next)
	var docError, jobError, state string
	var owner *string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT d.last_error,j.last_error,j.state,j.lease_owner FROM documents d JOIN ingest_jobs j ON j.document_id=d.id WHERE d.id=$1`, string(id)).Scan(&docError, &jobError, &state, &owner))
	require.Equal(t, "temporary failure", docError)
	require.Equal(t, docError, jobError)
	require.Equal(t, "pending", state)
	require.Nil(t, owner)
}

func TestCompleteRollsBackInvalidChunks(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "atomic completion")
	j, err := c.ClaimJob(t.Context(), "owner", time.Minute, 5)
	require.NoError(t, err)
	ok, err := c.CompleteJob(t.Context(), *j, []domain.Chunk{{ID: "invalid", Text: "text"}}, domain.IndexObservation{})
	require.Error(t, err)
	require.False(t, ok)
	var state string
	var jobs int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT status,(SELECT count(*) FROM ingest_jobs WHERE document_id=$1) FROM documents WHERE id=$1`, string(id)).Scan(&state, &jobs))
	require.Equal(t, "processing", state)
	require.Equal(t, 1, jobs)
}

func TestAcceptStoresDocumentFields(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	for _, label := range []string{"", "manual", "custom/type α"} {
		content := strings.Repeat("界", 150)
		req := jobsRequest(content)
		req.CallerSupplied = true
		req.DocType = label
		name, kind, key := "original.docx", "docx", "source-object"
		req.Document.FileName = &name
		req.Document.FileType = &kind
		req.Document.S3Key = &key
		req.Document.Metadata = map[string]any{"source": "archive"}
		r, err := c.AcceptDocument(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, r.Outcome)
		var stored, preview, docType, fileName, fileType, s3Key string
		var count int
		var metadata []byte
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT content,content_preview,metadata,doc_type,file_name,file_type,s3_key,chunk_count FROM documents WHERE id=$1`, string(r.DocumentID)).Scan(&stored, &preview, &metadata, &docType, &fileName, &fileType, &s3Key, &count))
		want := label
		if want == "" {
			want = "document"
		}
		require.Equal(t, content, stored)
		require.Equal(t, strings.Repeat("界", 120), preview)
		require.Equal(t, want, docType)
		require.Equal(t, name, fileName)
		require.Equal(t, kind, fileType)
		require.Equal(t, key, s3Key)
		require.Zero(t, count)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(metadata, &decoded))
		require.Equal(t, want, decoded["doc_type"])
		require.Equal(t, "archive", decoded["source"])
	}
}

func TestFailureTransitionRejectsLostLease(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "lost lease")
	j, err := c.ClaimJob(t.Context(), "current", time.Minute, 5)
	require.NoError(t, err)
	j.LeaseOwner = "stale"
	require.ErrorIs(t, c.FailJob(t.Context(), *j, "stale failure"), domain.ErrJobNotOwned)
}
