package integration

import (
	"context"
	"fmt"
	"strings"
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
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// lateIndex does not answer one request after lose is called. The request takes effect when land is called.
type lateIndex struct {
	*pc.MemoryIndex
	mu    sync.Mutex
	armed bool
	// crash ends the caller without an error, so its claim stays in the document row.
	crash bool
	late  func() error
}

func (l *lateIndex) lose(crash bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.armed, l.crash = true, crash
}

func (l *lateIndex) land(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	require.NotNil(t, l.late, "no request was lost")
	require.NoError(t, l.late())
}

func (l *lateIndex) apply(effect func() error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.armed {
		return effect()
	}
	l.armed, l.late = false, effect
	if l.crash {
		panic("worker stopped during the request")
	}
	return context.DeadlineExceeded
}

func (l *lateIndex) UpsertVectors(ctx context.Context, vectors []*pinecone.Vector) (n uint32, err error) {
	ctx = context.WithoutCancel(ctx)
	err = l.apply(func() (applyErr error) {
		n, applyErr = l.MemoryIndex.UpsertVectors(ctx, vectors)
		return applyErr
	})
	return n, err
}

func (l *lateIndex) DeleteVectorsByID(ctx context.Context, ids []string) error {
	ctx = context.WithoutCancel(ctx)
	return l.apply(func() error { return l.MemoryIndex.DeleteVectorsByID(ctx, ids) })
}

func (l *lateIndex) DeleteVectorsByFilter(ctx context.Context, filter *structpb.Struct) error {
	ctx = context.WithoutCancel(ctx)
	return l.apply(func() error { return l.MemoryIndex.DeleteVectorsByFilter(ctx, filter) })
}

// countedEmbedder counts the attempts that paid for the embedding of their document.
type countedEmbedder struct{ calls *atomic.Int64 }

func (e countedEmbedder) Embed(context.Context, string) ([]float32, error) {
	e.calls.Add(1)
	return []float32{1, 0}, nil
}

// eagerRetries counts the retries and starts each next attempt without the usual delay.
type eagerRetries struct {
	*pgstore.Client
	count *atomic.Int64
}

func (s eagerRetries) RetryJob(ctx context.Context, job domain.Job, _ time.Duration, reason string) error {
	s.count.Add(1)
	return s.Client.RetryJob(ctx, job, 0, reason)
}

// TestAttemptsAfterAVectorRequestWithoutAResult sends one request without a known result and gives the job to a
// worker with or without manifests. The document is published when the late request cannot reach the new vectors.
// Otherwise the job ends before the document is embedded again.
func TestAttemptsAfterAVectorRequestWithoutAResult(t *testing.T) {
	c := durableDatabase(t)
	_, err := c.Pool.Exec(t.Context(), `UPDATE document_deletion_activation SET activated_at=clock_timestamp()`)
	require.NoError(t, err)
	both := []bool{false, true}
	for _, tagged := range both {
		for _, manifests := range both {
			for _, deletes := range both {
				for _, stays := range both {
					for _, early := range both {
						name := fmt.Sprintf("tagged %t, manifests %t, deletes %t, claim stays %t, lands early %t", tagged, manifests, deletes, stays, early)
						t.Run(name, func(t *testing.T) {
							ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
							defer cancel()
							late := &lateIndex{MemoryIndex: pc.NewMemoryIndex(2)}
							index := pc.NewDriver(pc.NewClientForIndex(late, &config.Config{
								PineconeUpsertBatchSize: 100, PineconeTimeout: 5 * time.Second, PineconeMaxAttempts: 1, EmbeddingDimensions: 2,
							}, "index"))
							id := loseVectorRequest(ctx, t, c, index, late, name, tagged, deletes, stays)
							if early {
								late.land(t)
							}

							status, reason, embedded := runToEnd(ctx, t, c, index, id, manifests)
							if !early {
								late.land(t)
							}

							published, end := 1, "completed"
							if !tagged && (deletes || !manifests) {
								published, end = 0, "failed"
							}
							require.Equal(t, end, status, "reason: %s", reason)
							require.EqualValues(t, published, embedded, "embedding runs")
							if published == 0 {
								require.Contains(t, reason, "vector mutation is unresolved for the publication target")
								require.Contains(t, reason, "upload it under a new ID")
								if deletes {
									require.NotContains(t, reason, "HOSTED_VECTOR_MANIFEST")
								} else {
									require.Contains(t, reason, "HOSTED_VECTOR_MANIFEST=true")
								}
							}
							requireVisible(ctx, t, c, index, published)

							doc, err := c.GetDocument(ctx, id)
							require.NoError(t, err)
							require.NoError(t, cleanup.Remove(ctx, c, index, revisionSources{}, doc))
						})
					}
				}
			}
		}
	}
}

// runToEnd runs one worker until the document leaves the queue, which has to happen in one attempt.
func runToEnd(ctx context.Context, t *testing.T, c *pgstore.Client, index *pc.Driver, id domain.DocumentID, manifests bool) (status, reason string, embedded int64) {
	t.Helper()
	c.EnableHostedVectorManifests(manifests)
	if !manifests {
		// Such a worker first leaves the job to those with manifests.
		_, err := c.Pool.Exec(ctx, `UPDATE ingest_jobs SET next_attempt_at=next_attempt_at-interval '5 minutes',lease_until=lease_until-interval '5 minutes' WHERE document_id=$1`, id)
		require.NoError(t, err)
	}
	var calls, retries atomic.Int64
	w := worker.New(eagerRetries{c, &retries}, []pipeline.Stage{
		pipeline.NewChunkStage(chunker.NewChunker(128, 16)), pipeline.NewEmbedStage(countedEmbedder{&calls}, 1), pipeline.NewPersistStage(index),
	}, index, worker.Options{Workers: 1, MaxAttempts: 5, Owner: "next", Lease: time.Minute, JobTimeout: time.Minute, PollInterval: 10 * time.Millisecond, HostedVectorManifest: manifests})
	w.Start(ctx)
	defer func() { _ = w.ShutdownContext(ctx) }()
	require.Eventually(t, func() bool {
		err := c.Pool.QueryRow(ctx, `SELECT status,COALESCE(last_error,'') FROM documents WHERE id=$1`, id).Scan(&status, &reason)
		return err == nil && status != "processing"
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, w.ShutdownContext(ctx))
	require.Zero(t, retries.Load(), "retries: %s", reason)
	return status, reason, calls.Load()
}

func requireVisible(ctx context.Context, t *testing.T, c *pgstore.Client, index *pc.Driver, published int) {
	t.Helper()
	hits, err := index.Query(ctx, "", []float32{1, 0}, 10, "")
	require.NoError(t, err)
	visible, err := (pgstore.Visibility{Pool: c.Pool}).VisibleEvidence(ctx, hits)
	require.NoError(t, err)
	require.Len(t, visible, published, "the late request changes no published vector")
}

// TestDocumentSentAgainAfterAnUnpublishableJob follows the advice in the stored reason. The cleanup that ends the
// job is a broad delete, so the document stays unpublished when the result of that delete is unknown too.
func TestDocumentSentAgainAfterAnUnpublishableJob(t *testing.T) {
	c := durableDatabase(t)
	for _, lostCleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup without a result %t", lostCleanup), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			late := &lateIndex{MemoryIndex: pc.NewMemoryIndex(2)}
			index := pc.NewDriver(pc.NewClientForIndex(late, &config.Config{
				PineconeUpsertBatchSize: 100, PineconeTimeout: 5 * time.Second, PineconeMaxAttempts: 1, EmbeddingDimensions: 2,
			}, "index"))
			body := t.Name()
			id := loseVectorRequest(ctx, t, c, index, late, body, false, false, false)
			lateWrite := late.late
			if lostCleanup {
				late.lose(false)
			}
			status, reason, embedded := runToEnd(ctx, t, c, index, id, false)
			require.Equal(t, "failed", status)
			require.Zero(t, embedded)
			require.Equal(t, !lostCleanup, strings.Contains(reason, "HOSTED_VECTOR_MANIFEST=true"), "the advice has to work: %s", reason)

			result, err := c.AcceptDocument(ctx, domain.AcceptRequest{
				Document: domain.Document{ID: id, Content: body}, CallerSupplied: true, Fingerprint: chunker.Fingerprint(body), MaxPending: 5,
			})
			require.NoError(t, err)
			require.Equal(t, domain.AcceptRequeued, result.Outcome)
			status, reason, embedded = runToEnd(ctx, t, c, index, id, true)
			require.NoError(t, lateWrite())
			if lostCleanup {
				late.land(t)
				require.Equal(t, "failed", status)
				require.Contains(t, reason, "an earlier vector delete has no known result")
				require.Zero(t, embedded)
				requireVisible(ctx, t, c, index, 0)
				return
			}
			require.Equal(t, "completed", status, reason)
			require.EqualValues(t, 1, embedded)
			requireVisible(ctx, t, c, index, 1)
		})
	}
}

// loseVectorRequest accepts a document and runs a first attempt without manifests, whose last request to the
// index has no known result. The job then waits for its next attempt.
func loseVectorRequest(ctx context.Context, t *testing.T, c *pgstore.Client, index *pc.Driver, late *lateIndex, body string, tagged, deletes, stays bool) domain.DocumentID {
	t.Helper()
	id := domain.DocumentID(uuid.NewString())
	result, err := c.AcceptDocument(ctx, domain.AcceptRequest{
		Document: domain.Document{ID: id, Content: body}, CallerSupplied: true,
		Fingerprint: chunker.Fingerprint(body), MaxPending: 5, SupportsScopedVectors: tagged,
	})
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, result.Outcome)
	job, err := c.ClaimJob(ctx, "first", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, id, job.Document.ID)
	require.Equal(t, tagged, job.ScopedVectors)

	chunk := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: id, Text: body, Embedding: []float32{1, 0}, Metadata: map[string]any{}}
	remove := func(ctx context.Context) error { return index.DeleteByDocID(ctx, string(id)) }
	if tagged {
		chunk.Metadata[domain.VectorRevisionKey], chunk.Metadata[domain.VectorAttemptKey] = job.Incarnation, job.LeaseToken
		remove = func(ctx context.Context) error {
			return index.DeleteByAttempt(ctx, string(id), job.Incarnation, job.LeaseToken)
		}
	}
	request := func(ctx context.Context) error { return index.Upsert(ctx, "", []domain.Chunk{chunk}) }
	if deletes {
		require.NoError(t, c.MutateJobVectors(ctx, *job, request))
		request = remove
	}
	late.lose(stays)
	if stays {
		require.Panics(t, func() { _ = c.MutateJobVectors(ctx, *job, request) })
		_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
		require.NoError(t, err)
		_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE document_id=$1`, id)
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, c.MutateJobVectors(ctx, *job, request), context.DeadlineExceeded)
		require.NoError(t, c.RetryJob(ctx, *job, 0, "no answer"))
	}
	var pending, unknown bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT vector_mutation_pending,vector_mutation_uncertain FROM documents WHERE id=$1`, id).Scan(&pending, &unknown))
	require.Equal(t, stays, pending)
	require.Equal(t, !stays, unknown)
	return id
}
