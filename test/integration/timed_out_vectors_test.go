package integration

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/cleanup"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pc "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

// silentIndex accepts its first write and does not answer it. The write takes effect when land is called.
type silentIndex struct {
	*pc.MemoryIndex
	mu      sync.Mutex
	pending []*pinecone.Vector
	used    bool
}

func (s *silentIndex) UpsertVectors(ctx context.Context, vectors []*pinecone.Vector) (uint32, error) {
	s.mu.Lock()
	first := !s.used
	s.used = true
	if first {
		s.pending = vectors
	}
	s.mu.Unlock()
	if !first {
		return s.MemoryIndex.UpsertVectors(ctx, vectors)
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

func (s *silentIndex) land(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.MemoryIndex.UpsertVectors(t.Context(), s.pending)
	require.NoError(t, err)
}

// timedOutJobs reports how the first attempt ended and starts the next one without the usual delay, also when the
// worker would first leave the job to those with manifests.
type timedOutJobs struct {
	*pgstore.Client
	retried chan scheduledRetry
	proceed chan struct{}
}

type scheduledRetry struct {
	job    domain.Job
	delay  time.Duration
	reason string
}

func (s timedOutJobs) RetryJob(ctx context.Context, job domain.Job, delay time.Duration, reason string) error {
	s.retried <- scheduledRetry{job: job, delay: delay, reason: reason}
	<-s.proceed
	return s.Client.RetryJob(ctx, job, -5*time.Minute, reason)
}

func TestTimedOutWriteIsRetriedAndLeavesNoVectorBehind(t *testing.T) {
	c := durableDatabase(t)
	const body = "The archive opens on Monday."
	const timeout = 300 * time.Millisecond
	for _, tc := range []struct {
		name string
		// untagged is a document from before the activation of tagged vectors. All its attempts write the same IDs.
		untagged bool
		// early lands the unanswered write before the next attempt starts, otherwise it lands after the end.
		early       bool
		maxAttempts int
		status      string
		// reason is part of the stored reason of a failed document.
		reason string
		// left is how many vectors of the first attempt remain until the document is deleted.
		left int
	}{
		{name: "the attempts share their vector IDs", untagged: true, maxAttempts: 5, status: "failed", reason: "vector mutation is unresolved", left: 1},
		{name: "the write lands before the next attempt", early: true, maxAttempts: 5, status: "completed"},
		{name: "the write lands after the next attempt", maxAttempts: 5, status: "completed", left: 1},
		{name: "the write lands after the last attempt", maxAttempts: 1, status: "failed", reason: "context deadline exceeded", left: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if !tc.untagged {
				_, err := c.Pool.Exec(ctx, `UPDATE document_deletion_activation SET activated_at=clock_timestamp()`)
				require.NoError(t, err)
			}
			logs := &lockedLog{}
			testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(logs, nil)))
			id := domain.DocumentID(uuid.NewString())
			result, err := c.AcceptDocument(ctx, domain.AcceptRequest{
				Document: domain.Document{ID: id, Content: body}, CallerSupplied: true,
				Fingerprint: chunker.Fingerprint(body), MaxPending: 5, SupportsScopedVectors: true,
			})
			require.NoError(t, err)
			require.Equal(t, domain.AcceptAccepted, result.Outcome)

			silent := &silentIndex{MemoryIndex: pc.NewMemoryIndex(2)}
			index := pc.NewDriver(pc.NewClientForIndex(silent, &config.Config{
				PineconeUpsertBatchSize: 100, PineconeTimeout: timeout, PineconeMaxAttempts: 1, EmbeddingDimensions: 2,
			}, "index"))
			store := timedOutJobs{Client: c, retried: make(chan scheduledRetry, 5), proceed: make(chan struct{})}
			release := sync.OnceFunc(func() { close(store.proceed) })
			w := worker.New(store, []pipeline.Stage{
				pipeline.NewChunkStage(chunker.NewChunker(128, 16)), pipeline.NewEmbedStage(revisionEmbedder{1, 0}, 1), pipeline.NewPersistStage(index),
			}, index, worker.Options{Workers: 1, MaxAttempts: tc.maxAttempts, Owner: "worker", Lease: time.Minute, JobTimeout: 2 * time.Minute, PollInterval: 10 * time.Millisecond})
			w.Start(ctx)
			defer w.Shutdown()
			defer release()

			if tc.maxAttempts > 1 {
				retry := awaitRevisionEvent(ctx, t, store.retried, "retry of the timed-out attempt")
				require.GreaterOrEqual(t, retry.delay, 5*time.Second)
				require.LessOrEqual(t, retry.delay, 6*time.Second)
				require.Contains(t, retry.reason, "upsert to default namespace")
				require.Contains(t, retry.reason, "context deadline exceeded")
				require.NotContains(t, retry.reason, domain.ErrJobNotOwned.Error())
				if tc.early {
					silent.land(t)
				}
				release()
			}
			durableStatus(t, c, string(id), tc.status)
			w.Shutdown()
			line := "ingestion attempt failed, retry scheduled"
			if tc.status == "failed" {
				line = "ingestion failed"
			}
			require.Equal(t, 1, logs.count(line))
			require.Equal(t, 1, logs.count(" attempt=1 "))
			require.Equal(t, 1, logs.count("context deadline exceeded"))
			require.Zero(t, logs.count(body), "the log has no document text")
			var reason *string
			var uncertain, tagged bool
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT last_error,vector_mutation_uncertain,scoped_vectors FROM documents WHERE id=$1`, id).Scan(&reason, &uncertain, &tagged))
			require.Equal(t, !tc.untagged, tagged)
			require.True(t, uncertain, "the outcome of the request is recorded as unknown")
			published := 0
			if tc.status == "completed" {
				published = 1
			} else {
				require.NotNil(t, reason)
				require.Contains(t, *reason, tc.reason)
			}
			require.Equal(t, published, silent.Len(), "only the published vectors remain")

			if !tc.early {
				silent.land(t)
			}
			hits, err := index.Query(ctx, "", []float32{1, 0}, 10, "")
			require.NoError(t, err)
			require.Len(t, hits, published+tc.left)
			visible, err := (pgstore.Visibility{Pool: c.Pool}).VisibleEvidence(ctx, hits)
			require.NoError(t, err)
			require.Len(t, visible, published, "queries never use the late vectors")

			doc, err := c.GetDocument(ctx, id)
			require.NoError(t, err)
			require.NoError(t, cleanup.Remove(ctx, c, index, revisionSources{}, doc))
			require.Zero(t, silent.Len(), "the deletion of the document removes the late vectors")
		})
	}
}

// lockedOutIndex confirms its first write in time, but another session locks the document until the claim of
// the request has ended.
type lockedOutIndex struct {
	*pc.MemoryIndex
	c       *pgstore.Client
	id      domain.DocumentID
	used    atomic.Bool
	release chan error
}

func (l *lockedOutIndex) UpsertVectors(ctx context.Context, vectors []*pinecone.Vector) (uint32, error) {
	n, err := l.MemoryIndex.UpsertVectors(ctx, vectors)
	if err != nil || l.used.Swap(true) {
		return n, err
	}
	lockCtx := context.WithoutCancel(ctx)
	tx, err := l.c.Pool.Begin(lockCtx)
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec(lockCtx, `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE`, l.id); err != nil {
		return 0, errors.Join(err, tx.Rollback(lockCtx))
	}
	go func() {
		_, waitErr := tx.Exec(lockCtx, `SELECT pg_sleep_until(vector_mutation_until+interval '50 milliseconds') FROM documents WHERE id=$1`, l.id)
		l.release <- errors.Join(waitErr, tx.Rollback(lockCtx))
	}()
	return n, nil
}

func TestConfirmedWriteStoredTooLateIsRetried(t *testing.T) {
	c := durableDatabase(t)
	const body = "The archive opens on Monday."
	const cause = "its outcome was stored too late"
	for _, tc := range []struct {
		name        string
		untagged    bool
		maxAttempts int
		status      string
		reason      string
	}{
		{name: "the attempts share their vector IDs", untagged: true, maxAttempts: 5, status: "failed", reason: "vector mutation is unresolved"},
		{name: "each attempt has its own vectors", maxAttempts: 5, status: "completed"},
		{name: "last attempt", maxAttempts: 1, status: "failed", reason: cause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if !tc.untagged {
				_, err := c.Pool.Exec(ctx, `UPDATE document_deletion_activation SET activated_at=clock_timestamp()`)
				require.NoError(t, err)
			}
			logs := &lockedLog{}
			testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(logs, nil)))
			id := domain.DocumentID(uuid.NewString())
			result, err := c.AcceptDocument(ctx, domain.AcceptRequest{
				Document: domain.Document{ID: id, Content: body}, CallerSupplied: true,
				Fingerprint: chunker.Fingerprint(body), MaxPending: 5, SupportsScopedVectors: true,
			})
			require.NoError(t, err)
			require.Equal(t, domain.AcceptAccepted, result.Outcome)

			locked := &lockedOutIndex{MemoryIndex: pc.NewMemoryIndex(2), c: c, id: id, release: make(chan error, 1)}
			index := pc.NewDriver(pc.NewClientForIndex(locked, &config.Config{
				PineconeUpsertBatchSize: 100, PineconeTimeout: 500 * time.Millisecond, PineconeMaxAttempts: 1, EmbeddingDimensions: 2,
			}, "index"))
			store := timedOutJobs{Client: c, retried: make(chan scheduledRetry, 5), proceed: make(chan struct{})}
			release := sync.OnceFunc(func() { close(store.proceed) })
			w := worker.New(store, []pipeline.Stage{
				pipeline.NewChunkStage(chunker.NewChunker(128, 16)), pipeline.NewEmbedStage(revisionEmbedder{1, 0}, 1), pipeline.NewPersistStage(index),
			}, index, worker.Options{Workers: 1, MaxAttempts: tc.maxAttempts, Owner: "worker", Lease: time.Minute, JobTimeout: 2 * time.Minute, PollInterval: 10 * time.Millisecond})
			w.Start(ctx)
			defer w.Shutdown()
			defer release()

			require.NoError(t, awaitRevisionEvent(ctx, t, locked.release, "end of the lock"))
			if tc.maxAttempts > 1 {
				retry := awaitRevisionEvent(ctx, t, store.retried, "retry of the attempt")
				require.GreaterOrEqual(t, retry.delay, 5*time.Second)
				require.LessOrEqual(t, retry.delay, 6*time.Second)
				require.Contains(t, retry.reason, cause)
				var status string
				require.NoError(t, c.Pool.QueryRow(ctx, `SELECT status FROM documents WHERE id=$1`, id).Scan(&status))
				require.Equal(t, "processing", status, "nothing is published")
				release()
			}
			durableStatus(t, c, string(id), tc.status)
			w.Shutdown()
			line := "ingestion attempt failed, retry scheduled"
			if tc.maxAttempts == 1 {
				line = "ingestion failed"
			}
			require.Equal(t, 1, logs.count(" attempt=1 "))
			require.Equal(t, 1, logs.count(cause))
			require.GreaterOrEqual(t, logs.count(line), 1)
			require.Zero(t, logs.count(body), "the log has no document text")
			var reason *string
			var uncertain bool
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT last_error,vector_mutation_uncertain FROM documents WHERE id=$1`, id).Scan(&reason, &uncertain))
			require.True(t, uncertain, "the outcome of the request is recorded as unknown")
			published := 0
			if tc.status == "completed" {
				published = 1
			} else {
				require.NotNil(t, reason)
				require.Contains(t, *reason, tc.reason)
			}
			require.Equal(t, published, locked.Len(), "only the published vectors remain")
		})
	}
}
