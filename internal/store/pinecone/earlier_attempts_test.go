package pinecone

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pg "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// attemptIndex is a complete index that counts requests and lets a test act on one of them.
type attemptIndex struct {
	*MemoryIndex
	// listError is the answer of an index that refuses to list.
	listError error
	// afterRead runs when a listing or a query has its result, before the caller gets it.
	afterRead func(ids []string)
	// onDelete gets each delete request, of any kind, and runs instead of it when it returns true.
	onDelete func(apply func() error) (bool, error)
	// hide leaves an ID out of a listing.
	hide func(id string) bool
	// delayed keeps deleted vectors visible until the next cleanup starts.
	delayed bool
	pending []func() error

	lists, queries, deletes, filterDeletes int
}

func (i *attemptIndex) ListVectors(ctx context.Context, req *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
	i.lists++
	if err := i.settle(); err != nil {
		return nil, err
	}
	if i.listError != nil {
		return nil, i.listError
	}
	res, err := i.MemoryIndex.ListVectors(ctx, req)
	if err != nil {
		return nil, err
	}
	if i.hide != nil {
		res.VectorIds = slices.DeleteFunc(res.VectorIds, func(id *string) bool { return i.hide(*id) })
	}
	if i.afterRead != nil {
		ids := make([]string, len(res.VectorIds))
		for n, id := range res.VectorIds {
			ids[n] = *id
		}
		i.afterRead(ids)
	}
	return res, nil
}

func (i *attemptIndex) QueryByVectorValues(ctx context.Context, req *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
	i.queries++
	res, err := i.MemoryIndex.QueryByVectorValues(ctx, req)
	if err == nil && i.listError != nil && i.afterRead != nil {
		ids := make([]string, len(res.Matches))
		for n, match := range res.Matches {
			ids[n] = match.Vector.Id
		}
		i.afterRead(ids)
	}
	return res, err
}

func (i *attemptIndex) DeleteVectorsByID(ctx context.Context, ids []string) error {
	i.deletes++
	return i.remove(func() error { return i.MemoryIndex.DeleteVectorsByID(context.WithoutCancel(ctx), ids) })
}

func (i *attemptIndex) DeleteVectorsByFilter(ctx context.Context, filter *structpb.Struct) error {
	i.filterDeletes++
	return i.remove(func() error { return i.MemoryIndex.DeleteVectorsByFilter(context.WithoutCancel(ctx), filter) })
}

func (i *attemptIndex) remove(apply func() error) error {
	if i.onDelete != nil {
		if handled, err := i.onDelete(apply); handled {
			return err
		}
	}
	if i.delayed {
		i.pending = append(i.pending, apply)
		return nil
	}
	return apply()
}

// settle makes delayed deletes visible.
func (i *attemptIndex) settle() error {
	var err error
	for _, apply := range i.pending {
		err = errors.Join(err, apply())
	}
	i.pending = nil
	return err
}

// A pod index is known to refuse a listing with either code.
var errPodListing = status.Error(codes.InvalidArgument, "List is only supported for serverless indexes")

func newAttemptIndex(withoutListing bool) (*attemptIndex, *Client) {
	index := &attemptIndex{MemoryIndex: NewMemoryIndex(2)}
	if withoutListing {
		index.listError = errPodListing
	}
	return index, &Client{
		defaultConn: index, ownershipFilters: ownershipFilters{document: true, revision: true, attempt: true},
		batchSize: 100, timeout: 5 * time.Second, maxAttempts: 1, dims: 2,
	}
}

// eachLookup runs a test with a prefix listing and with the query used by an index that has none.
func eachLookup(t *testing.T, run func(t *testing.T, withoutListing bool)) {
	t.Helper()
	t.Run("listing", func(t *testing.T) { run(t, false) })
	t.Run("query", func(t *testing.T) { run(t, true) })
}

func attemptChunks(doc domain.DocumentID, revision, attempt string, count int) []domain.Chunk {
	chunks := make([]domain.Chunk, count)
	for i := range chunks {
		text := fmt.Sprintf("Record %d of the archive.", i)
		chunks[i] = domain.Chunk{
			ID:         domain.ChunkID(uuid.NewSHA1(uuid.NameSpaceOID, []byte(string(doc)+text)).String()),
			DocumentID: doc, Index: i, Text: text, TokenCount: 6, Embedding: attemptVector(text),
			Metadata: map[string]any{domain.VectorRevisionKey: revision, domain.VectorAttemptKey: attempt},
		}
	}
	return chunks
}

// attemptVector gives each text its own score, equal in every attempt.
func attemptVector(text string) []float32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(text))
	angle := float64(h.Sum32()) / math.MaxUint32
	return []float32{float32(math.Cos(angle)), float32(math.Sin(angle))}
}

func TestEarlierAttemptsAreDeletedByListedID(t *testing.T) {
	for _, tt := range []struct{ copies, lists, deletes int }{
		{copies: 0, lists: 1, deletes: 0},
		{copies: 30, lists: 1, deletes: 1},
		{copies: 100, lists: 1, deletes: 1},
		{copies: 250, lists: 3, deletes: 1},
		{copies: 1100, lists: 11, deletes: 2},
	} {
		t.Run(fmt.Sprintf("%d copies", tt.copies), func(t *testing.T) {
			index, client := newAttemptIndex(false)
			require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev", "first", tt.copies/2)))
			require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev", "second", tt.copies-tt.copies/2)))
			kept := append(attemptChunks("doc", "rev2", "first", 3), attemptChunks("doc2", "rev", "first", 3)...)
			require.NoError(t, client.Upsert(t.Context(), "", kept))

			require.NoError(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"))
			require.Equal(t, len(kept), index.Len(), "other incarnations and documents stay")
			require.Equal(t, [4]int{tt.lists, tt.deletes, 0, 0}, [4]int{index.lists, index.deletes, index.filterDeletes, index.queries})
			started := (tt.copies + 99) / 100
			require.LessOrEqual(t, index.lists+index.deletes, 2*started+1)
		})
	}
}

func TestEarlierAttemptsWithoutListingAreDeletedByID(t *testing.T) {
	for _, tt := range []struct{ copies, queries, deletes int }{
		{copies: 0, queries: 1, deletes: 0},
		{copies: 30, queries: 1, deletes: 1},
		{copies: 467, queries: 1, deletes: 1},
		{copies: maxQueryIDs + 10, queries: 2, deletes: 11},
	} {
		t.Run(fmt.Sprintf("%d copies", tt.copies), func(t *testing.T) {
			index, client := newAttemptIndex(true)
			// Without an index on document_revision the query also returns other incarnations.
			client.ownershipFilters = ownershipFilters{document: true}
			kept := attemptChunks("doc", "rev2", "first", 3)
			require.NoError(t, client.Upsert(t.Context(), "", kept))
			require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev", "first", tt.copies)))
			require.NoError(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"))
			require.Equal(t, len(kept), index.Len())
			require.Equal(t, [4]int{1, tt.queries, tt.deletes, 0}, [4]int{index.lists, index.queries, index.deletes, index.filterDeletes})
			if tt.copies > 0 {
				require.LessOrEqual(t, index.lists+index.queries+index.deletes, 2*((tt.copies+99)/100)+1)
			}
		})
	}
}

func TestOnlyARefusedListingUsesTheQuery(t *testing.T) {
	for _, tt := range []struct {
		err     error
		queries int
	}{
		{err: errPodListing, queries: 1},
		{err: status.Error(codes.Unimplemented, "unknown method"), queries: 1},
		{err: status.Error(codes.InvalidArgument, "limit must be positive")},
	} {
		index, client := newAttemptIndex(false)
		index.listError = tt.err
		err := client.DeleteEarlierAttempts(t.Context(), "doc", "rev")
		require.Equal(t, tt.queries, index.queries)
		if tt.queries == 0 {
			require.ErrorIs(t, err, tt.err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestEarlierAttemptsRefuseARepeatedPage(t *testing.T) {
	_, client := newAttemptIndex(false)
	pages, token := 0, "next"
	client.defaultConn = &fakeIndexConn{list: func(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
		pages++
		if pages > 5 {
			return &pinecone.ListVectorsResponse{}, nil
		}
		return &pinecone.ListVectorsResponse{NextPaginationToken: &token}, nil
	}}
	require.ErrorContains(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"), "did not advance")
	require.Equal(t, 2, pages)
}

func TestEarlierAttemptsReportAPageThatHidesOthers(t *testing.T) {
	index, client := newAttemptIndex(true)
	index.delayed = true
	require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev", "first", maxQueryIDs+10)))
	require.ErrorContains(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"), "obscures")
	require.Equal(t, 2, index.queries)
}

func TestEarlierAttemptsNeedAFilterWithoutListing(t *testing.T) {
	index, client := newAttemptIndex(true)
	client.ownershipFilters = ownershipFilters{}
	require.ErrorContains(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"), "without an indexed doc_id")
	require.Zero(t, index.queries+index.deletes+index.filterDeletes)
}

// An index can still return vectors for a while after it acknowledged their deletion.
func TestStaleReadsDoNotFailTheAttempt(t *testing.T) {
	eachLookup(t, func(t *testing.T, withoutListing bool) {
		index, client := newAttemptIndex(withoutListing)
		require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev", "first", 3)))
		index.onDelete = func(func() error) (bool, error) { return true, nil }
		require.NoError(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"))
		require.Equal(t, 1, index.deletes)
	})
}

func TestEarlierAttemptsReportFailedReads(t *testing.T) {
	_, client := newAttemptIndex(false)
	client.defaultConn = &fakeIndexConn{list: func(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
		return nil, status.Error(codes.Unavailable, "listing is down")
	}}
	require.ErrorContains(t, client.DeleteEarlierAttempts(t.Context(), "doc", "rev"), "listing is down")
	for _, target := range [][2]string{{"", "rev"}, {"doc", ""}, {"doc/x", "rev"}, {"doc", "rev/x"}} {
		require.ErrorContains(t, client.DeleteEarlierAttempts(t.Context(), target[0], target[1]), "invalid document revision")
	}
}

func attemptDatabase(t *testing.T, activated bool) *pg.Client {
	t.Helper()
	db, err := pg.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(db.Pool.Close)
	require.NoError(t, db.RunMigrations(t.Context()))
	if activated {
		_, err = db.Pool.Exec(t.Context(), `UPDATE document_deletion_activation SET activated_at=clock_timestamp()`)
		require.NoError(t, err)
	}
	return db
}

func acceptAttemptDocument(t *testing.T, db *pg.Client, body string) domain.DocumentID {
	t.Helper()
	id := domain.DocumentID(uuid.NewString())
	accepted, err := db.AcceptDocument(t.Context(), domain.AcceptRequest{
		Document: domain.Document{ID: id, Content: body}, CallerSupplied: true,
		Fingerprint: chunker.Fingerprint(string(id) + body), MaxPending: 10, SupportsScopedVectors: true,
	})
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	return id
}

func claimAttempt(t *testing.T, db *pg.Client) domain.Job {
	t.Helper()
	job, err := db.ClaimJob(t.Context(), "same-worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.True(t, job.ScopedVectors)
	return *job
}

func writeAttempt(t *testing.T, db *pg.Client, client *Client, job domain.Job) []domain.Chunk {
	t.Helper()
	chunks := attemptChunks(job.Document.ID, job.Incarnation, job.LeaseToken, 12)
	require.NoError(t, db.MutateJobVectors(t.Context(), job, func(ctx context.Context) error {
		return client.Upsert(ctx, "", chunks)
	}))
	return chunks
}

func attemptIDs(index *attemptIndex, token string) []string {
	return slices.DeleteFunc(index.IDs(), func(id string) bool { return !strings.Contains(id, "/"+token+"/") })
}

// The released job keeps its owner and its attempt number, so only the lease token tells both apart.
func TestWorkerWithoutItsTokenDeletesNothing(t *testing.T) {
	db := attemptDatabase(t, true)
	for _, resumes := range []string{"before the listing", "between listing and delete"} {
		eachLookup(t, func(t *testing.T, withoutListing bool) {
			t.Run(resumes, func(t *testing.T) {
				index, client := newAttemptIndex(withoutListing)
				acceptAttemptDocument(t, db, "Records of the archive.")
				earlier := claimAttempt(t, db)
				writeAttempt(t, db, client, earlier)
				require.NoError(t, db.ReleaseJob(t.Context(), earlier))
				old := claimAttempt(t, db)

				var current domain.Job
				var chunks []domain.Chunk
				takeOver := func() {
					require.NoError(t, db.ReleaseJob(t.Context(), old))
					current = claimAttempt(t, db)
					require.Equal(t, old.Attempts, current.Attempts)
					require.Equal(t, old.LeaseOwner, current.LeaseOwner)
					require.NotEqual(t, old.LeaseToken, current.LeaseToken)
					chunks = writeAttempt(t, db, client, current)
				}
				var read []string
				if resumes == "before the listing" {
					takeOver()
					index.afterRead = func(ids []string) { read = append(read, ids...) }
				} else {
					index.afterRead = func(ids []string) {
						index.afterRead = nil
						read = append(read, ids...)
						takeOver()
					}
				}
				err := db.MutateJobVectors(t.Context(), old, func(ctx context.Context) error {
					return client.DeleteEarlierAttempts(ctx, string(old.Document.ID), old.Incarnation)
				})
				index.afterRead = nil
				require.ErrorIs(t, err, domain.ErrJobNotOwned)
				require.NotEmpty(t, read)
				seesCurrent := slices.ContainsFunc(read, func(id string) bool { return strings.Contains(id, current.LeaseToken) })
				require.Equal(t, resumes == "before the listing", seesCurrent)
				require.Zero(t, index.deletes)
				require.Zero(t, index.filterDeletes)
				require.Len(t, attemptIDs(index, current.LeaseToken), len(chunks))

				completed, err := db.CompleteJob(t.Context(), current, chunks, domain.IndexObservation{})
				require.NoError(t, err)
				require.True(t, completed)
			})
		})
	}
}

// attemptJobs fails completions and retries without delay.
type attemptJobs struct {
	*pg.Client
	failures int
	retried  []string
}

func (s *attemptJobs) CompleteJob(ctx context.Context, job domain.Job, chunks []domain.Chunk, observation domain.IndexObservation) (bool, error) {
	if s.failures > 0 {
		s.failures--
		return false, errors.New("database is unreachable")
	}
	return s.Client.CompleteJob(ctx, job, chunks, observation)
}

func (s *attemptJobs) RetryJob(ctx context.Context, job domain.Job, _ time.Duration, reason string) error {
	s.retried = append(s.retried, reason)
	return s.Client.RetryJob(ctx, job, 0, reason)
}

type attemptEmbedder struct{}

func (attemptEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	return attemptVector(text), nil
}

func runAttempts(t *testing.T, jobs *attemptJobs, client *Client, id domain.DocumentID, maxAttempts int, want string) {
	t.Helper()
	driver, ok := tracing.WrapVectorStore(NewDriver(client), "pinecone").(interface {
		domain.VectorStore
		domain.VectorDeleter
	})
	require.True(t, ok)
	w := worker.New(jobs, []pipeline.Stage{
		pipeline.NewChunkStage(chunker.NewChunker(16, 0)), pipeline.NewEmbedStage(attemptEmbedder{}, 1), pipeline.NewPersistStage(driver),
	}, driver, worker.Options{Workers: 1, Owner: "same-worker", Lease: time.Minute, MaxAttempts: maxAttempts, PollInterval: 5 * time.Millisecond})
	w.Start(t.Context())
	defer w.Shutdown()
	require.Eventually(t, func() bool {
		var state string
		err := jobs.Pool.QueryRow(t.Context(), `SELECT status FROM documents WHERE id=$1`, id).Scan(&state)
		return err == nil && state == want
	}, 30*time.Second, 5*time.Millisecond)
}

func attemptBody(records int) string {
	var body strings.Builder
	for i := range records {
		fmt.Fprintf(&body, "Record %d names the shelf, the year and the keeper of archive box %d.\n\n", i, i*7)
	}
	return body.String()
}

func requireUsable(t *testing.T, db *pg.Client, client *Client, index *attemptIndex, id domain.DocumentID) {
	t.Helper()
	var chunks int
	require.NoError(t, db.Pool.QueryRow(t.Context(), `SELECT chunk_count FROM documents WHERE id=$1`, id).Scan(&chunks))
	require.Greater(t, chunks, 10)
	hits, err := NewDriver(client).QueryFiltered(t.Context(), []float32{1, 0}, 10, domain.VectorFilter{})
	require.NoError(t, err)
	require.Len(t, hits, 10)
	usable, err := pg.Visibility{Pool: db.Pool}.VisibleEvidence(t.Context(), hits)
	require.NoError(t, err)
	t.Logf("%d chunks, %d vectors, %d of %d results usable", chunks, index.Len(), len(usable), len(hits))
	require.Equal(t, chunks, index.Len())
	require.Len(t, usable, 10)
}

func TestFailedCompletionsLeaveNoVectors(t *testing.T) {
	for _, activated := range []bool{true, false} {
		db := attemptDatabase(t, activated)
		for failures := range 3 {
			t.Run(fmt.Sprintf("tagged=%t/%d failures", activated, failures), func(t *testing.T) {
				index, client := newAttemptIndex(false)
				id := acceptAttemptDocument(t, db, attemptBody(40))
				jobs := &attemptJobs{Client: db, failures: failures}
				runAttempts(t, jobs, client, id, 5, "completed")
				require.Len(t, jobs.retried, failures)
				requireUsable(t, db, client, index, id)
			})
		}
	}
}

// The index shows deleted vectors until the next attempt starts. One failed completion must not cost more
// than one attempt, however many vectors it left.
func TestDelayedReadsCostNoAttempt(t *testing.T) {
	db := attemptDatabase(t, true)
	eachLookup(t, func(t *testing.T, withoutListing bool) {
		index, client := newAttemptIndex(withoutListing)
		index.delayed = true
		id := acceptAttemptDocument(t, db, attemptBody(400))
		jobs := &attemptJobs{Client: db, failures: 1}
		runAttempts(t, jobs, client, id, 5, "completed")
		require.Len(t, jobs.retried, 1)
		require.Greater(t, index.Len(), 2*cleanupPageSize)
		require.NoError(t, index.settle())
		requireUsable(t, db, client, index, id)
	})
}

// The first cleanup that has something to delete gets no answer. Its request takes effect only after
// the next attempt was published.
func TestLateDeleteSparesThePublishedAttempt(t *testing.T) {
	db := attemptDatabase(t, true)
	eachLookup(t, func(t *testing.T, withoutListing bool) {
		index, client := newAttemptIndex(withoutListing)
		id := acceptAttemptDocument(t, db, attemptBody(40))
		var late func() error
		index.onDelete = func(apply func() error) (bool, error) {
			if late != nil {
				return false, nil
			}
			late = apply
			return true, status.Error(codes.DeadlineExceeded, "no answer")
		}
		jobs := &attemptJobs{Client: db, failures: 1}
		runAttempts(t, jobs, client, id, 5, "completed")
		require.NotNil(t, late)
		requireUsable(t, db, client, index, id)
		require.NoError(t, late())
		requireUsable(t, db, client, index, id)
		require.Len(t, jobs.retried, 2, "a cleanup without an answer ends the attempt with a retry")
		require.Contains(t, jobs.retried[1], "remove previous vectors")
		require.Zero(t, index.filterDeletes)
	})
}

// The cleanup after a final failure also removes vectors that a listing does not show yet.
func TestFinalFailureRemovesVectorsMissingFromTheListing(t *testing.T) {
	db := attemptDatabase(t, true)
	index, client := newAttemptIndex(false)
	index.hide = func(string) bool { return true }
	id := acceptAttemptDocument(t, db, attemptBody(40))
	runAttempts(t, &attemptJobs{Client: db, failures: 1}, client, id, 1, "failed")
	require.Zero(t, index.Len())
}
