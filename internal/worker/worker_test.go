package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type leaseTestStore struct {
	mu        sync.Mutex
	jobs      []domain.Job
	events    chan string
	heartbeat bool
	delay     time.Duration
}

func leaseStore(n int) *leaseTestStore {
	s := &leaseTestStore{events: make(chan string, 100), heartbeat: true}
	for range n {
		s.jobs = append(s.jobs, domain.Job{Document: domain.Document{ID: "doc", Content: "text"}, Attempts: 1})
	}
	return s
}
func (s *leaseTestStore) ClaimJob(_ context.Context, owner string, _ time.Duration, _ int) (*domain.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.jobs) == 0 {
		return nil, nil
	}
	j := s.jobs[0]
	j.LeaseOwner = owner
	s.jobs = s.jobs[1:]
	return &j, nil
}
func (s *leaseTestStore) HeartbeatJob(context.Context, domain.Job, time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heartbeat, nil
}
func (s *leaseTestStore) CompleteJob(context.Context, domain.Job, []domain.Chunk, domain.IndexObservation) (bool, error) {
	s.events <- "completed"
	return true, nil
}
func (*leaseTestStore) PostponeJob(context.Context, domain.Job, time.Duration, string) error {
	return nil
}

func (s *leaseTestStore) RetryJob(ctx context.Context, _ domain.Job, d time.Duration, _ string) error {
	s.mu.Lock()
	s.delay = d
	s.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.events <- "retry"
	return nil
}
func (s *leaseTestStore) FailJob(context.Context, domain.Job, string) error {
	s.events <- "failed"
	return nil
}
func (s *leaseTestStore) ReleaseJob(ctx context.Context, _ domain.Job) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.events <- "released"
	return nil
}
func (*leaseTestStore) DocumentExists(context.Context, domain.DocumentID) (bool, error) {
	return true, nil
}

type leaseTestStage struct{ run func(context.Context) error }

func (leaseTestStage) ID() pipeline.StageID                                       { return pipeline.StageEmbed }
func (s leaseTestStage) Run(ctx context.Context, _ *pipeline.IngestContext) error { return s.run(ctx) }
func leaseWorker(s *leaseTestStore, st pipeline.Stage, workers int) *Worker {
	return New(s, []pipeline.Stage{st}, nil, Options{Workers: workers, MaxAttempts: 5, Lease: 300 * time.Millisecond, JobTimeout: time.Second, PollInterval: time.Millisecond, Owner: "test"})
}
func leaseEvent(t *testing.T, s *leaseTestStore, want string) {
	t.Helper()
	select {
	case got := <-s.events:
		require.Equal(t, want, got)
	case <-time.After(3 * time.Second):
		t.Fatal("no job state transition")
	}
}
func TestRetryableErrorIsRescheduled(t *testing.T) {
	s := leaseStore(1)
	w := leaseWorker(s, leaseTestStage{func(context.Context) error { return errors.New("temporary") }}, 1)
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s, "retry")
	s.mu.Lock()
	defer s.mu.Unlock()
	require.GreaterOrEqual(t, s.delay, 5*time.Second)
	require.LessOrEqual(t, s.delay, 6*time.Second)
}
func TestPermanentErrorMarksDocumentFailed(t *testing.T) {
	s := leaseStore(1)
	w := leaseWorker(s, leaseTestStage{func(context.Context) error { return domain.Permanent(errors.New("invalid")) }}, 1)
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s, "failed")
}

// unpublishableStore answers whether a job can still be published.
type unpublishableStore struct {
	*leaseTestStore
	answer error
	asked  chan domain.Job
}

func (s unpublishableStore) CheckPublication(_ context.Context, job domain.Job) error {
	s.asked <- job
	return s.answer
}

func (unpublishableStore) StoreOCRText(context.Context, domain.Job, string) error { return nil }

type countingExtractor struct{ calls atomic.Int64 }

func (e *countingExtractor) Extract(context.Context, domain.Job) (string, error) {
	e.calls.Add(1)
	return "", errors.New("ocr: no answer")
}

func TestUnpublishableJobEndsBeforeItsPaidWork(t *testing.T) {
	for _, tc := range []struct {
		name      string
		answer    error
		manifests bool
		event     string
		extracted int64
	}{
		{name: "no attempt can publish", answer: domain.Permanent(errors.New("unresolved")), event: "failed"},
		{name: "no attempt with a manifest can publish", answer: domain.Permanent(errors.New("unresolved")), manifests: true, event: "failed"},
		{name: "the check has no answer", answer: errors.New("connection refused"), event: "retry"},
		{name: "publication is possible", event: "retry", extracted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := unpublishableStore{leaseTestStore: leaseStore(1), answer: tc.answer, asked: make(chan domain.Job, 1)}
			key := "scan.pdf"
			s.jobs[0].Document.S3Key, s.jobs[0].Document.TextSource = &key, "ocr_pending"
			extractor := &countingExtractor{}
			stage := leaseTestStage{func(context.Context) error { t.Error("the document was embedded"); return nil }}
			w := New(s, []pipeline.Stage{stage}, nil, Options{Workers: 1, MaxAttempts: 5, Lease: time.Second, JobTimeout: time.Second, PollInterval: time.Millisecond, Owner: "test", OCR: extractor, HostedVectorManifest: tc.manifests})
			w.Start(t.Context())
			defer w.Shutdown()
			leaseEvent(t, s.leaseTestStore, tc.event)
			require.Len(t, s.asked, 1)
			require.Equal(t, tc.manifests, (<-s.asked).RevisionID != "", "the check knows whether the attempt uses a manifest")
			require.Equal(t, tc.extracted, extractor.calls.Load())
		})
	}
}

// answersInTurn gives one answer before the attempt and the next one after its cleanup.
type answersInTurn struct {
	*leaseTestStore
	answers []error
	reason  chan string
}

func (s *answersInTurn) CheckPublication(context.Context, domain.Job) error {
	answer := s.answers[0]
	s.answers = s.answers[1:]
	return answer
}

func (s *answersInTurn) FailJob(_ context.Context, _ domain.Job, reason string) error {
	s.reason <- reason
	return nil
}

func TestReasonOfAnUnpublishableDocumentIsReadAfterTheCleanup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after error
		want  string
	}{
		{name: "the cleanup lost its result", after: fmt.Errorf("%w: delete", domain.ErrVectorTargetUnresolved), want: "delete"},
		{name: "the second check has no answer", after: errors.New("connection refused"), want: "write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := domain.Permanent(fmt.Errorf("%w: write", domain.ErrVectorTargetUnresolved))
			s := &answersInTurn{leaseTestStore: leaseStore(1), answers: []error{before, tc.after}, reason: make(chan string, 1)}
			w := New(s, nil, nil, Options{Workers: 1, MaxAttempts: 5, Lease: time.Second, JobTimeout: time.Second, PollInterval: time.Millisecond, Owner: "test"})
			w.Start(t.Context())
			defer w.Shutdown()
			select {
			case reason := <-s.reason:
				require.Contains(t, reason, domain.ErrVectorTargetUnresolved.Error()+": "+tc.want)
			case <-time.After(5 * time.Second):
				t.Fatal("the job did not end")
			}
		})
	}
}

func TestHeartbeatLossCancelsJob(t *testing.T) {
	s := leaseStore(1)
	s.heartbeat = false
	cause := make(chan error, 1)
	w := leaseWorker(s, leaseTestStage{func(ctx context.Context) error { <-ctx.Done(); cause <- context.Cause(ctx); return ctx.Err() }}, 1)
	w.Start(t.Context())
	defer w.Shutdown()
	select {
	case err := <-cause:
		require.ErrorIs(t, err, errLeaseLost)
	case <-time.After(hangGuard):
		t.Fatal("lease loss did not cancel processing")
	}
	w.Shutdown()
	select {
	case event := <-s.events:
		t.Fatalf("lost owner changed job: %s", event)
	default:
	}
}
func TestShutdownReleasesLease(t *testing.T) {
	s := leaseStore(1)
	started := make(chan struct{})
	w := leaseWorker(s, leaseTestStage{func(ctx context.Context) error { close(started); <-ctx.Done(); return ctx.Err() }}, 1)
	w.Start(t.Context())
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, w.ShutdownContext(ctx), context.Canceled)
	leaseEvent(t, s, "released")
	w.Shutdown()
}
func TestWorkersProcessJobsInParallel(t *testing.T) {
	s := leaseStore(2)
	entered := make(chan struct{}, 2)
	finish := make(chan struct{})
	w := leaseWorker(s, leaseTestStage{func(ctx context.Context) error {
		entered <- struct{}{}
		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}, 2)
	w.Start(t.Context())
	defer w.Shutdown()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(hangGuard):
			t.Fatal("documents did not process in parallel")
		}
	}
	close(finish)
	leaseEvent(t, s, "completed")
	leaseEvent(t, s, "completed")
}

func TestJobTimeoutReschedulesWithDetachedContext(t *testing.T) {
	s := leaseStore(1)
	w := leaseWorker(s, leaseTestStage{func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}, 1)
	w.opts.JobTimeout = 5 * time.Millisecond
	w.opts.Lease = time.Second
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s, "retry")
}
func TestExhaustedAttemptMarksDocumentFailed(t *testing.T) {
	s := leaseStore(1)
	s.jobs[0].Attempts = 5
	w := leaseWorker(s, leaseTestStage{func(context.Context) error { return errors.New("temporary") }}, 1)
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s, "failed")
}

type leaseVectorRecorder struct{ events chan string }

func (leaseVectorRecorder) DeleteAllVectorsInNamespace(context.Context, string) error { return nil }
func (v leaseVectorRecorder) DeleteByDocID(context.Context, string) error {
	v.events <- "delete"
	return nil
}
func TestEveryAttemptDeletesVectorsBeforeStages(t *testing.T) {
	for _, attempt := range []int{1, 2} {
		t.Run(strconv.Itoa(attempt), func(t *testing.T) {
			s := leaseStore(1)
			s.jobs[0].Attempts = attempt
			w := leaseWorker(s, leaseTestStage{func(context.Context) error { s.events <- "stage"; return nil }}, 1)
			w.vectors = leaseVectorRecorder{s.events}
			w.Start(t.Context())
			defer w.Shutdown()
			leaseEvent(t, s, "delete")
			leaseEvent(t, s, "stage")
			leaseEvent(t, s, "completed")
		})
	}
}
func TestTerminalCleanupPrecedesFailure(t *testing.T) {
	s := leaseStore(1)
	s.jobs[0].Attempts = 2
	w := leaseWorker(s, leaseTestStage{func(context.Context) error { s.events <- "stage"; return domain.Permanent(errors.New("invalid")) }}, 1)
	w.vectors = leaseVectorRecorder{s.events}
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s, "delete")
	leaseEvent(t, s, "stage")
	leaseEvent(t, s, "delete")
	leaseEvent(t, s, "failed")
}
func TestTerminalFailureDoesNotDeleteAfterLeaseLoss(t *testing.T) {
	s := leaseStore(1)
	s.jobs[0].Attempts = 2
	w := leaseWorker(s, leaseTestStage{func(context.Context) error {
		s.mu.Lock()
		s.heartbeat = false
		s.mu.Unlock()
		return domain.Permanent(errors.New("invalid"))
	}}, 1)
	w.vectors = leaseVectorRecorder{s.events}
	w.process(t.Context(), s.jobs[0])
	leaseEvent(t, s, "delete")
	require.Empty(t, s.events)
}

type leaseRenewalStore struct {
	*leaseTestStore
	renewals atomic.Int32
	// counted receives the number of each renewal, so a waiter never polls.
	counted chan int32
}

func (s *leaseRenewalStore) HeartbeatJob(context.Context, domain.Job, time.Duration) (bool, error) {
	select {
	case s.counted <- s.renewals.Add(1):
	default:
	}
	return true, nil
}

// leaseBlockingVectors lets the first deletion pass, which runs before the stages. The second one is
// the cleanup after the permanent failure. It ends only once the lease was renewed twice after the
// cleanup began, so a lease that is not renewed during the cleanup holds it until hangGuard.
type leaseBlockingVectors struct {
	store *leaseRenewalStore
	calls int
	// before is the number of renewals when the cleanup began.
	before int32
}

func (*leaseBlockingVectors) DeleteAllVectorsInNamespace(context.Context, string) error { return nil }
func (v *leaseBlockingVectors) DeleteByDocID(ctx context.Context, _ string) error {
	v.calls++
	if v.calls == 1 {
		return nil
	}
	v.before = v.store.renewals.Load()
	guard := time.After(hangGuard)
	for {
		select {
		case n := <-v.store.counted:
			if n >= v.before+2 {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-guard:
			return errors.New("lease was not renewed during cleanup")
		}
	}
}

// TestTerminalCleanupKeepsHeartbeatActive checks that the lease is renewed while the vectors of a job are
// removed after a permanent failure, when the time limit of the job has already passed. The stage waits
// for that limit, so the cleanup always begins after it, however long the steps before the stage take.
// The limit leaves room for those steps, so a slow machine does not end the job before its stage runs.
func TestTerminalCleanupKeepsHeartbeatActive(t *testing.T) {
	s := &leaseRenewalStore{leaseTestStore: leaseStore(1), counted: make(chan int32, 64)}
	vectors := &leaseBlockingVectors{store: s}
	var limitEnded atomic.Bool
	stage := leaseTestStage{func(ctx context.Context) error {
		<-ctx.Done()
		limitEnded.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
		return domain.Permanent(errors.New("invalid"))
	}}
	w := New(s, []pipeline.Stage{stage}, vectors, Options{Workers: 1, MaxAttempts: 5, Lease: 300 * time.Millisecond, JobTimeout: 300 * time.Millisecond, PollInterval: time.Millisecond, Owner: "renewal"})
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s.leaseTestStore, "failed")
	w.Shutdown()
	require.True(t, limitEnded.Load(), "the stage must end by the time limit of the job")
	require.Equal(t, 2, vectors.calls)
	require.GreaterOrEqual(t, s.renewals.Load(), vectors.before+2)
}

type visibilityEmbedStage struct{}

func (visibilityEmbedStage) ID() pipeline.StageID { return pipeline.StageEmbed }
func (visibilityEmbedStage) Run(_ context.Context, ic *pipeline.IngestContext) error {
	ic.Chunks = []domain.Chunk{{ID: "chunk", DocumentID: ic.DocumentID, Embedding: []float32{1, 0}}}
	return nil
}

type laggingVectorStore struct {
	domain.VectorStore
	probed chan struct{}
}

func (*laggingVectorStore) Upsert(context.Context, string, []domain.Chunk) error { return nil }
func (s *laggingVectorStore) QueryFiltered(context.Context, []float32, int, domain.VectorFilter) ([]domain.ScoredChunk, error) {
	select {
	case s.probed <- struct{}{}:
	default:
	}
	return nil, nil
}

func TestShutdownCompletesJobWaitingForVisibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := leaseStore(1)
		vs := &laggingVectorStore{probed: make(chan struct{}, 1)}
		stages := []pipeline.Stage{visibilityEmbedStage{}, pipeline.NewPersistStage(vs, pipeline.WithVisibilityWait(30*time.Second))}
		w := New(s, stages, nil, Options{Workers: 1, MaxAttempts: 5, Lease: 2 * time.Minute, JobTimeout: 15 * time.Minute, PollInterval: time.Second, Owner: "test"})
		w.Start(t.Context())
		<-vs.probed
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		start := time.Now()
		require.NoError(t, w.ShutdownContext(ctx))
		require.Zero(t, time.Since(start))
		require.Equal(t, "completed", <-s.events)
	})
}

type collectionStage struct{ got chan string }

func (collectionStage) ID() pipeline.StageID { return pipeline.StageChunk }
func (s collectionStage) Run(_ context.Context, ic *pipeline.IngestContext) error {
	s.got <- ic.Collection
	return nil
}
func TestProcessorPassesCollection(t *testing.T) {
	s := leaseStore(1)
	s.jobs[0].Collection = "archive"
	got := make(chan string, 1)
	w := leaseWorker(s, collectionStage{got: got}, 1)
	w.Start(t.Context())
	defer w.Shutdown()
	leaseEvent(t, s, "completed")
	require.Equal(t, "archive", <-got)
}

func TestManifestedWorkerTargetsOnlyFencedRevision(t *testing.T) {
	s := leaseStore(2)
	s.jobs[0].Incarnation = uuid.NewString()
	s.jobs[0].Attempts = 1
	s.jobs[0].LeaseToken = "lease-1"
	s.jobs[1].Incarnation = s.jobs[0].Incarnation
	s.jobs[1].Attempts = 2
	s.jobs[1].LeaseToken = "lease-2"

	vecs := &revisionVectorRecorder{activeChunks: map[string]domain.Chunk{}}
	rev2 := revisionIDForAttempt(s.jobs[1], "test")
	vecs.activeChunks[domain.FormatRevisionVectorID("doc", rev2, 0)] = domain.Chunk{
		ID: "pub-0", DocumentID: "doc", Index: 0, RevisionID: rev2,
	}

	// Delayed attempt 1 fails permanently (exercising both pre-upsert at run() and terminal cleanup in process()).
	w := New(s, []pipeline.Stage{leaseTestStage{func(_ context.Context) error {
		return domain.Permanent(errors.New("delayed attempt 1 failed"))
	}}}, vecs, Options{
		HostedVectorManifest: true, Workers: 1, MaxAttempts: 5,
		Lease: 500 * time.Millisecond, JobTimeout: time.Second, PollInterval: time.Millisecond, Owner: "test",
	})
	w.process(t.Context(), s.jobs[0])
	leaseEvent(t, s, "failed")

	vecs.mu.Lock()
	defer vecs.mu.Unlock()
	require.Zero(t, vecs.docDeletes, "manifested mode must never call document-wide DeleteByDocID")
	want := revisionVectorDelete{
		documentID: string(s.jobs[0].Document.ID),
		revisionID: revisionIDForAttempt(s.jobs[0], "test"),
	}
	require.Equal(t, []revisionVectorDelete{want, want}, vecs.revDeletes, "both pre-upsert and terminal cleanup must target attempt 1's fenced revision")
	require.Contains(t, vecs.activeChunks, domain.FormatRevisionVectorID("doc", rev2, 0), "attempt 2's active vectors must remain intact")
}

type manifestRejectingStore struct {
	*leaseTestStore
	persistCalls int
	persistErr   error
}

func (s *manifestRejectingStore) PersistVectorManifest(context.Context, domain.Job, domain.VectorManifest) error {
	s.persistCalls++
	return s.persistErr
}
func (*manifestRejectingStore) GetVectorManifest(context.Context, string) (*domain.VectorManifest, error) {
	return nil, nil
}
func (*manifestRejectingStore) ListDocumentVectorManifests(context.Context, domain.DocumentID, string) ([]domain.VectorManifest, error) {
	return nil, nil
}
func (*manifestRejectingStore) ClaimVectorCleanup(context.Context, string, time.Duration, time.Duration) (*domain.VectorCleanupTask, error) {
	return nil, nil
}
func (*manifestRejectingStore) RenewVectorCleanup(context.Context, domain.VectorCleanupTask, time.Duration) (bool, error) {
	return true, nil
}
func (*manifestRejectingStore) AdvanceVectorCleanup(context.Context, domain.VectorCleanupTask, int) (bool, error) {
	return true, nil
}
func (*manifestRejectingStore) DeferVectorCleanup(context.Context, domain.VectorCleanupTask, string, time.Duration, int, string) (bool, error) {
	return true, nil
}
func (*manifestRejectingStore) CompleteVectorCleanup(context.Context, domain.VectorCleanupTask) (bool, error) {
	return true, nil
}
func (*manifestRejectingStore) ReleaseVectorCleanup(context.Context, domain.VectorCleanupTask) error {
	return nil
}

type upsertSpyStore struct {
	domain.VectorStore
	upserts int
	write   func([]domain.Chunk) error
}

func (u *upsertSpyStore) Upsert(_ context.Context, _ string, chunks []domain.Chunk) error {
	u.upserts++
	if u.write != nil {
		return u.write(chunks)
	}
	return nil
}

func TestHostedManifestUsesClaimedIncarnation(t *testing.T) {
	base := leaseStore(1)
	s := &manifestRejectingStore{leaseTestStore: base}
	vecs := &revisionVectorRecorder{}
	job := base.jobs[0]
	job.Incarnation, job.Tenant = uuid.NewString(), uuid.NewString()
	job.ScopedVectors = true
	job.LeaseToken = uuid.NewString()
	owner := "test"
	var wantDeletes []revisionVectorDelete
	spy := &upsertSpyStore{write: func(chunks []domain.Chunk) error {
		require.Equal(t, len(wantDeletes)+1, s.persistCalls, "intent precedes each upsert")
		require.Len(t, chunks, 1)
		chunk := chunks[0]
		revision := revisionIDForAttempt(job, owner)
		require.Equal(t, job.Incarnation, chunk.VectorIncarnation)
		require.Equal(t, revision, chunk.RevisionID)
		require.Equal(t, domain.FormatRevisionVectorID(job.Document.ID, revision, 0), chunk.VectorID)
		require.Equal(t, job.Tenant, chunk.Metadata[domain.VectorTenantKey])
		require.NotContains(t, chunk.Metadata, domain.VectorRevisionKey)
		require.NotContains(t, chunk.Metadata, domain.VectorAttemptKey)
		wantDeletes = append(wantDeletes, revisionVectorDelete{documentID: string(job.Document.ID), revisionID: revision})
		if len(wantDeletes) == 1 {
			return errors.New("provider unavailable")
		}
		return nil
	}}
	w := New(s, []pipeline.Stage{visibilityEmbedStage{}, pipeline.NewPersistStage(spy)}, vecs, Options{
		HostedVectorManifest: true, MaxAttempts: 5, Lease: time.Second, JobTimeout: time.Second, Owner: owner,
	})
	ctx := domain.WithVectorIncarnation(t.Context(), uuid.NewString())
	w.process(ctx, job)
	leaseEvent(t, base, "retry")
	job.Attempts++
	job.LeaseToken = uuid.NewString()
	w.process(ctx, job)
	leaseEvent(t, base, "completed")
	require.Len(t, wantDeletes, 2)
	require.NotEqual(t, wantDeletes[0].revisionID, wantDeletes[1].revisionID)
	require.Equal(t, wantDeletes, vecs.revDeletes)
	require.Zero(t, vecs.docDeletes)
}

func TestHostedManifestInvalidClaimAndCancellationDoNotDispatch(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(strconv.FormatBool(canceled), func(t *testing.T) {
			base := leaseStore(1)
			store := &manifestRejectingStore{leaseTestStore: base}
			vectors := &revisionVectorRecorder{}
			spy := &upsertSpyStore{}
			job := base.jobs[0]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := "failed"
			if canceled {
				job.Incarnation = uuid.NewString()
				cancel()
				want = "released"
			}
			stages := []pipeline.Stage{visibilityEmbedStage{}, pipeline.NewPersistStage(spy)}
			w := New(store, stages, vectors, Options{
				HostedVectorManifest: true, MaxAttempts: 1, Lease: time.Second, JobTimeout: time.Second, Owner: "test",
			})
			w.process(ctx, job)
			leaseEvent(t, base, want)
			require.Zero(t, store.persistCalls)
			require.Zero(t, spy.upserts)
			require.Empty(t, vectors.revDeletes)
			require.Zero(t, vectors.docDeletes)
		})
	}
}

func TestManifestedWorkerAbortsUpsertWhenManifestLeaseCheckFails(t *testing.T) {
	t.Run("transient manifest error retries without upsert", func(t *testing.T) {
		base := leaseStore(1)
		base.jobs[0].Incarnation = uuid.NewString()
		s := &manifestRejectingStore{leaseTestStore: base, persistErr: errors.New("db unavailable")}
		vecs := &revisionVectorRecorder{activeChunks: map[string]domain.Chunk{}}
		spy := &upsertSpyStore{}
		stages := []pipeline.Stage{visibilityEmbedStage{}, pipeline.NewPersistStage(spy)}
		w := New(s, stages, vecs, Options{
			HostedVectorManifest: true, Workers: 1, MaxAttempts: 5,
			Lease: 500 * time.Millisecond, JobTimeout: time.Second, PollInterval: time.Millisecond, Owner: "test",
		})
		w.process(t.Context(), s.jobs[0])
		leaseEvent(t, base, "retry")
		require.Equal(t, 1, s.persistCalls)
		require.Zero(t, spy.upserts, "no upsert may run after manifest failure")
	})

	t.Run("lost lease aborts cleanly without upsert or retry", func(t *testing.T) {
		base := leaseStore(1)
		base.jobs[0].Incarnation = uuid.NewString()
		s := &manifestRejectingStore{leaseTestStore: base, persistErr: domain.ErrJobNotOwned}
		vecs := &revisionVectorRecorder{activeChunks: map[string]domain.Chunk{}}
		spy := &upsertSpyStore{}
		stages := []pipeline.Stage{visibilityEmbedStage{}, pipeline.NewPersistStage(spy)}
		w := New(s, stages, vecs, Options{
			HostedVectorManifest: true, Workers: 1, MaxAttempts: 5,
			Lease: 500 * time.Millisecond, JobTimeout: time.Second, PollInterval: time.Millisecond, Owner: "test",
		})
		w.process(t.Context(), s.jobs[0])
		require.Equal(t, 1, s.persistCalls)
		require.Zero(t, spy.upserts, "no upsert may run after manifest lease rejection")
		select {
		case ev := <-base.events:
			t.Fatalf("unexpected job state transition %q on ErrJobNotOwned", ev)
		default:
		}
	})
}

type modeFencedLeaseStore struct {
	*profileCapableStore
	completed  domain.Job
	released   domain.Job
	exists     bool
	releaseErr error
}

func (s *modeFencedLeaseStore) CompleteJob(_ context.Context, job domain.Job, _ []domain.Chunk, _ domain.IndexObservation) (bool, error) {
	s.completed = job
	return false, fmt.Errorf("publish: %w", domain.ErrAuthzModeMismatch)
}

func (s *modeFencedLeaseStore) ReleaseJob(ctx context.Context, job domain.Job) error {
	s.released = job
	if s.releaseErr != nil {
		return s.releaseErr
	}
	return s.leaseTestStore.ReleaseJob(ctx, job)
}

func (s *modeFencedLeaseStore) DocumentExists(context.Context, domain.DocumentID) (bool, error) {
	return s.exists, nil
}

func TestCorpusModeMismatchReleasesOwnedLease(t *testing.T) {
	for _, tc := range []struct {
		name            string
		hosted, deleted bool
		attempt         int
		releaseErr      error
	}{
		{name: "retry budget remains", attempt: 1},
		{name: "retry budget exhausted", attempt: 5},
		{name: "lease moved", attempt: 5, releaseErr: domain.ErrJobNotOwned},
		{name: "hosted document remains", hosted: true, attempt: 5},
		{name: "hosted document deleted", hosted: true, deleted: true, attempt: 5, releaseErr: domain.ErrJobNotOwned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := leaseStore(1)
			store := &modeFencedLeaseStore{profileCapableStore: newProfileCapableStore(base), exists: !tc.deleted, releaseErr: tc.releaseErr}
			queued := &base.jobs[0]
			queued.Document.ID = domain.DocumentID(uuid.NewString())
			queued.Incarnation, queued.LeaseToken, queued.Attempts = uuid.NewString(), uuid.NewString(), tc.attempt

			var vectors domain.VectorDeleter
			var recorder *revisionVectorRecorder
			opts := Options{HostedVectorManifest: tc.hosted, Owner: "test", MaxAttempts: 5, Lease: time.Minute, JobTimeout: time.Second}
			if tc.hosted {
				queued.PDF = &domain.PDFExtraction{Profile: domain.LayoutPDFProfile, Coverage: domain.PDFComplete}
				opts.OCR = analyzerOnlyOCR{}
				recorder = &revisionVectorRecorder{activeChunks: make(map[string]domain.Chunk)}
				vectors = recorder
			}
			w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error { return nil }}}, vectors, opts)
			claimed, err := w.claim(t.Context())
			require.NoError(t, err)
			require.NotNil(t, claimed)
			require.Equal(t, []profileClaimCall{{method: "profiles", text: tc.hosted, layout: tc.hosted}}, store.calls)
			job := *claimed
			var wantDeletes []revisionVectorDelete
			if tc.hosted {
				_, err := uuid.Parse(string(job.Document.ID))
				require.NoError(t, err, "hosted cleanup must exercise a valid claimed document ID")
				deletion := revisionVectorDelete{
					documentID: string(job.Document.ID),
					revisionID: revisionIDForAttempt(job, opts.Owner),
				}
				wantDeletes = append(wantDeletes, deletion)
				if tc.deleted {
					wantDeletes = append(wantDeletes, deletion)
				}
			}
			w.process(t.Context(), job)
			require.Equal(t, job.LeaseToken, store.completed.LeaseToken)
			require.Equal(t, store.completed, store.released, "release must retain the exact attempt identity")
			if tc.releaseErr == nil {
				leaseEvent(t, base, "released")
			}
			require.Empty(t, base.events, "fenced publication must neither retry nor fail the job")
			if tc.hosted {
				require.Equal(t, wantDeletes, recorder.revDeletes, "cleanup must target the claimed document and revision")
				require.Zero(t, recorder.docDeletes)
			}
		})
	}
}

// reasonStore reports how a job ended: rescheduled or failed, with the stored reason.
type reasonStore struct {
	*leaseTestStore
	outcome chan string
}

func (s *reasonStore) RetryJob(_ context.Context, _ domain.Job, _ time.Duration, reason string) error {
	s.outcome <- "retried: " + reason
	return nil
}

func (s *reasonStore) FailJob(_ context.Context, _ domain.Job, reason string) error {
	s.outcome <- "failed: " + reason
	return nil
}

// refusedLastChunkStage makes a document of twenty chunks, the last of which the endpoint refuses.
type refusedLastChunkStage struct{}

func (refusedLastChunkStage) ID() pipeline.StageID { return pipeline.StageChunk }

func (refusedLastChunkStage) Run(_ context.Context, ic *pipeline.IngestContext) error {
	for i := range 20 {
		text := "plain"
		if i == 19 {
			text = "refuse me"
		}
		ic.Chunks = append(ic.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprint("c", i)), Index: i, Text: text})
	}
	return nil
}

func TestRefusedEmbeddingIngestionOutcome(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	const prefix = "pipeline: stage embed failed: embed_stage: chunk c19: "
	for _, tc := range []struct {
		provider string
		status   int
		kind     string
		outcome  string
		// reason is the whole stored reason when it is known, so that the mark adds no text.
		reason string
		// retryAfter is the Retry-After header of the refusal, which announces a temporary one.
		// A throttled document waits up to two minutes, so its rows ask for longer.
		retryAfter string
	}{
		{"bedrock", 400, "ValidationException", "failed: ", "", ""},
		{"bedrock", 400, "ValidationException", "failed: ", "", "5"},
		{"bedrock", 403, "AccessDeniedException", "retried: ", "", ""},
		{"bedrock", 404, "ResourceNotFoundException", "retried: ", "", ""},
		{"openai", 400, "", "failed: ", prefix + "openai: HTTP status 400", ""},
		{"openai", 413, "", "failed: ", prefix + "openai: HTTP status 413", ""},
		{"openai", 422, "", "failed: ", prefix + "openai: HTTP status 422", ""},
		{"openai", 400, "", "retried: ", prefix + "openai: HTTP status 400", "5"},
		{"openai", 413, "", "retried: ", prefix + "openai: HTTP status 413", "5"},
		{"openai", 422, "", "retried: ", prefix + "openai: HTTP status 422", "5"},
		{"openai", 401, "", "retried: ", prefix + "openai: HTTP status 401", ""},
		{"openai", 402, "", "retried: ", prefix + "openai: HTTP status 402", ""},
		{"openai", 403, "", "retried: ", prefix + "openai: HTTP status 403", ""},
		{"openai", 404, "", "retried: ", prefix + "openai: HTTP status 404", ""},
		{"openai", 415, "", "retried: ", prefix + "openai: HTTP status 415", ""},
		{"openai", 408, "", "retried: ", prefix + "openai: HTTP status 408: upstream service timed out", ""},
		{"openai", 409, "", "retried: ", prefix + "openai: HTTP status 409", ""},
		{"openai", 424, "", "retried: ", prefix + "openai: HTTP status 424", ""},
		{"openai", 429, "", "retried: ", prefix + "openai: HTTP status 429: upstream service is busy", "3600"},
		{"bedrock", 500, "InternalServerException", "retried: ", "", ""},
		{"openai", 500, "", "retried: ", prefix + "openai: HTTP status 500", ""},
		{"openai", 503, "", "retried: ", prefix + "openai: HTTP status 503: upstream service is busy", "3600"},
		{"openai", 504, "", "retried: ", prefix + "openai: HTTP status 504: upstream service timed out", ""},
		// Status 0 closes the connection without an answer.
		{"openai", 0, "", "retried: ", prefix + "openai: HTTP request failed: connection closed by the server", ""},
	} {
		t.Run(fmt.Sprintf("%s/%d/retry-after=%q", tc.provider, tc.status, tc.retryAfter), func(t *testing.T) {
			var requests int
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				requests++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(string(body), "refuse me") {
					if tc.status == 0 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err == nil {
							_ = conn.Close()
						}
						return
					}
					if tc.kind != "" {
						w.Header().Set("X-Amzn-Errortype", tc.kind)
					}
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"message":"private provider detail"}`)
					return
				}
				if tc.provider == "openai" {
					_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"embedding":[1,0]}`)
			}))
			t.Cleanup(server.Close)
			t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", server.URL)
			cfg := &config.Config{
				AWSRegion: "us-east-1", AWSAccessKeyID: "test-key", AWSSecretKey: "test-secret", AWSMaxAttempts: 1,
				BedrockEmbedModel: "amazon.titan-embed-text-v2:0", OpenAIBaseURL: server.URL, OpenAIEmbeddingModel: "embed",
				EmbeddingDimensions: 2, EmbedConcurrency: 1, EmbedTimeout: 5 * time.Second,
			}
			var emb domain.EmbeddingProvider
			var err error
			if tc.provider == "openai" {
				emb, err = embedder.NewOpenAIEmbedder(cfg)
			} else {
				emb, err = embedder.NewBedrockEmbedder(t.Context(), cfg)
			}
			require.NoError(t, err)
			store := &reasonStore{leaseTestStore: leaseStore(1), outcome: make(chan string, 4)}
			w := New(store, []pipeline.Stage{refusedLastChunkStage{}, pipeline.NewEmbedStage(emb, 1)}, nil,
				Options{Owner: "w", Workers: 1, MaxAttempts: 5, Lease: 3 * time.Second, PollInterval: time.Millisecond, JobTimeout: 10 * time.Second})
			w.Start(t.Context())
			defer w.Shutdown()
			select {
			case got := <-store.outcome:
				require.True(t, strings.HasPrefix(got, tc.outcome), got)
				if tc.reason != "" {
					require.Equal(t, tc.outcome+tc.reason, got)
				}
				require.NotContains(t, got, "model provider rejected")
			case <-time.After(10 * time.Second):
				t.Fatal("the job did not end")
			}
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, 20, requests, "one request per chunk, and no other attempt")
		})
	}
}

// refusedChunkStage makes a document of twenty chunks, one of which the endpoint refuses.
type refusedChunkStage struct{ refused int }

func (refusedChunkStage) ID() pipeline.StageID { return pipeline.StageChunk }

func (s refusedChunkStage) Run(_ context.Context, ic *pipeline.IngestContext) error {
	for i := range 20 {
		text := "plain"
		if i == s.refused {
			text = "refuse me"
		}
		ic.Chunks = append(ic.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprint("c", i)), Index: i, Text: text})
	}
	return nil
}

func TestRefusedInputStopsTheDocument(t *testing.T) {
	const refused = 10
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests.Add(1)
		if strings.Contains(string(body), "refuse me") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The other inputs are slow, so that requests are open when the refusal arrives.
		select {
		case <-time.After(50 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
	}))
	t.Cleanup(server.Close)
	emb, err := embedder.NewOpenAIEmbedder(&config.Config{
		OpenAIBaseURL: server.URL, OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 2,
		EmbedConcurrency: 4, EmbedTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	store := &reasonStore{leaseTestStore: leaseStore(1), outcome: make(chan string, 4)}
	w := New(store, []pipeline.Stage{refusedChunkStage{refused: refused}, pipeline.NewEmbedStage(emb, 4)}, nil,
		Options{Owner: "w", Workers: 1, MaxAttempts: 5, Lease: 3 * time.Second, PollInterval: time.Millisecond, JobTimeout: 10 * time.Second})
	w.Start(t.Context())
	defer w.Shutdown()
	select {
	case got := <-store.outcome:
		require.Equal(t, "failed: pipeline: stage embed failed: embed_stage: chunk c10: openai: HTTP status 400", got,
			"the reason is the refusal and not the cancellation of the open requests")
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not end")
	}
	require.Less(t, requests.Load(), int32(20), "a refusal stops the requests that were not sent")
	select {
	case got := <-store.outcome:
		t.Fatalf("the job ended twice: %s", got)
	case <-time.After(200 * time.Millisecond):
	}
}

// throttleStore records the outcome of a job and the lease renewals.
type throttleStore struct {
	*leaseTestStore
	outcome chan string
	beats   atomic.Int64
}

func (s *throttleStore) HeartbeatJob(context.Context, domain.Job, time.Duration) (bool, error) {
	s.beats.Add(1)
	return true, nil
}

func (s *throttleStore) CompleteJob(_ context.Context, _ domain.Job, chunks []domain.Chunk, _ domain.IndexObservation) (bool, error) {
	vectors := 0
	for _, ch := range chunks {
		if len(ch.Embedding) == 2 {
			vectors++
		}
	}
	s.outcome <- fmt.Sprintf("completed: %d vectors", vectors)
	return true, nil
}

func (s *throttleStore) RetryJob(_ context.Context, _ domain.Job, _ time.Duration, reason string) error {
	s.outcome <- "retried: " + reason
	return nil
}

func (s *throttleStore) FailJob(_ context.Context, _ domain.Job, reason string) error {
	s.outcome <- "failed: " + reason
	return nil
}

func (s *throttleStore) ReleaseJob(context.Context, domain.Job) error {
	s.outcome <- "released"
	return nil
}

// throttledEmbedWorker ingests twenty chunks with an embedder that, like queries,
// has one request slot.
func throttledEmbedWorker(t *testing.T, url string, store *throttleStore, jobTimeout time.Duration) (*Worker, domain.EmbeddingProvider) {
	t.Helper()
	emb, err := embedder.NewOpenAIEmbedder(&config.Config{
		OpenAIBaseURL: url, OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 2, EmbedConcurrency: 1, EmbedTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	return New(store, []pipeline.Stage{refusedChunkStage{refused: -1}, pipeline.NewEmbedStage(emb, 1)}, nil,
		Options{Owner: "w", Workers: 1, MaxAttempts: 5, Lease: 300 * time.Millisecond, PollInterval: time.Millisecond, JobTimeout: jobTimeout}), emb
}

func TestThrottledEmbeddingCompletesTheDocument(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, retryAfter := range []string{"1", ""} {
			t.Run(fmt.Sprintf("%d/retry-after=%q", status, retryAfter), func(t *testing.T) {
				t.Parallel()
				store := &throttleStore{leaseTestStore: leaseStore(1), outcome: make(chan string, 4)}
				// The endpoint accepts fifteen requests, then refuses the others for a second.
				var mu sync.Mutex
				var requests, embedded int
				var refusedAt time.Time
				var beatsAtRefusal, beatsAfterWait int64 = 0, -1
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					mu.Lock()
					defer mu.Unlock()
					requests++
					if requests > 15 && (refusedAt.IsZero() || time.Since(refusedAt) < time.Second) {
						if refusedAt.IsZero() {
							refusedAt, beatsAtRefusal = time.Now(), store.beats.Load()
						}
						if retryAfter != "" {
							w.Header().Set("Retry-After", retryAfter)
						}
						w.WriteHeader(status)
						return
					}
					if !refusedAt.IsZero() && beatsAfterWait < 0 {
						beatsAfterWait = store.beats.Load()
					}
					embedded++
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
				}))
				t.Cleanup(server.Close)
				w, _ := throttledEmbedWorker(t, server.URL, store, 30*time.Second)
				w.Start(t.Context())
				defer w.Shutdown()
				select {
				case got := <-store.outcome:
					require.Equal(t, "completed: 20 vectors", got, "one attempt")
				case <-time.After(10 * time.Second):
					t.Fatal("the job did not end")
				}
				mu.Lock()
				defer mu.Unlock()
				require.Equal(t, 21, requests, "one refused request, and each chunk once")
				require.Equal(t, 20, embedded)
				require.GreaterOrEqual(t, beatsAfterWait-beatsAtRefusal, int64(5), "the lease is renewed during the wait")
			})
		}
	}
}

// hangGuard only ends a wait that never returns. The tests judge what the code
// returned, never how long it took.
const hangGuard = 30 * time.Second

func TestShutdownDuringEmbeddingWait(t *testing.T) {
	refused := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if requests.Add(1) == 1 {
			defer close(refused)
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	store := &throttleStore{leaseTestStore: leaseStore(1), outcome: make(chan string, 4)}
	w, emb := throttledEmbedWorker(t, server.URL, store, 5*time.Minute)
	w.Start(t.Context())
	select {
	case <-refused:
	case <-time.After(10 * time.Second):
		t.Fatal("no embedding request")
	}
	// A query during the wait has the request slot and is not repeated.
	// The server asks for a wait of a minute, so a query that waited for the
	// limit would still be waiting when the guard ends the test.
	queryCtx, stopQuery := context.WithTimeout(t.Context(), hangGuard)
	defer stopQuery()
	_, err := emb.Embed(queryCtx, "question")
	require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(2), requests.Load())
	// The shutdown ends with its own deadline, not with the wait of the job.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	guarded, stopGuard := context.WithTimeout(t.Context(), hangGuard)
	defer stopGuard()
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- w.ShutdownContext(ctx) }()
	select {
	case err := <-shutdownErr:
		require.ErrorIs(t, err, context.DeadlineExceeded, "the job is still waiting at the deadline")
	case <-guarded.Done():
		t.Fatal("the shutdown waited for the job instead of ending with its deadline")
	}
	close(store.outcome)
	var outcomes []string
	for outcome := range store.outcome {
		outcomes = append(outcomes, outcome)
	}
	require.Equal(t, []string{"released"}, outcomes, "released once, with no retry and no failure")
	require.Equal(t, int32(2), requests.Load())
}

// A document whose embedding cannot get AWS credentials is retried, and its
// reason keeps the credential service's text.
func TestMissingCredentialsRetryTheDocument(t *testing.T) {
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			_, _ = io.WriteString(w, "token")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(metadata.Close)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", metadata.URL)
	var requests atomic.Int32
	bedrock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(bedrock.Close)
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", bedrock.URL)
	emb, err := embedder.NewBedrockEmbedder(t.Context(), &config.Config{
		AWSRegion: "us-east-1", AWSMaxAttempts: 1, BedrockEmbedModel: "amazon.titan-embed-text-v2:0",
		EmbeddingDimensions: 2, EmbedConcurrency: 1, EmbedTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	store := &reasonStore{leaseTestStore: leaseStore(1), outcome: make(chan string, 4)}
	w := New(store, []pipeline.Stage{refusedChunkStage{refused: -1}, pipeline.NewEmbedStage(emb, 1)}, nil,
		Options{Owner: "w", Workers: 1, MaxAttempts: 5, Lease: 3 * time.Second, PollInterval: time.Millisecond, JobTimeout: 10 * time.Second})
	w.Start(t.Context())
	defer w.Shutdown()
	select {
	case got := <-store.outcome:
		// The mark adds no text: the reason is the one stored before it.
		require.Equal(t, "retried: pipeline: stage embed failed: embed_stage: chunk c0: embedder: invoke model: "+
			"operation error Bedrock Runtime: InvokeModel, get identity: get credentials: failed to refresh cached credentials, "+
			"no EC2 IMDS role found, operation error ec2imds: GetMetadata, http response error StatusCode: 404, request to EC2 IMDS failed", got)
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not end")
	}
	require.Zero(t, requests.Load(), "no request reaches the model provider")
}

func throttledStage(wait time.Duration) leaseTestStage {
	return leaseTestStage{func(context.Context) error {
		return fmt.Errorf("embed_stage: openai: HTTP status 429: %w", domain.UpstreamThrottled(wait))
	}}
}

func TestThrottledRetryFollowsTheProviderWait(t *testing.T) {
	tests := []struct {
		name    string
		attempt int
		err     error
		lo, hi  time.Duration
	}{
		{name: "no wait", attempt: 1, err: domain.UpstreamThrottled(0), lo: 5 * time.Second, hi: 6 * time.Second},
		{name: "wait below the backoff", attempt: 1, err: domain.UpstreamThrottled(3 * time.Second), lo: 5 * time.Second, hi: 6 * time.Second},
		{name: "wait above the backoff", attempt: 1, err: domain.UpstreamThrottled(10 * time.Minute), lo: 10 * time.Minute, hi: 10*time.Minute + time.Second},
		{name: "wait below a later backoff", attempt: 4, err: domain.UpstreamThrottled(10 * time.Second), lo: 40 * time.Second, hi: 41 * time.Second},
		{name: "backoff at its bound", attempt: 10, err: domain.UpstreamThrottled(time.Minute), lo: 5 * time.Minute, hi: 5*time.Minute + time.Second},
		{name: "wait above the bound of the backoff", attempt: 10, err: domain.UpstreamThrottled(6 * time.Minute), lo: 6 * time.Minute, hi: 6*time.Minute + time.Second},
		{name: "exactly one hour", attempt: 1, err: domain.UpstreamThrottled(time.Hour), lo: time.Hour, hi: time.Hour + time.Second},
		{name: "one hour and one second", attempt: 1, err: domain.UpstreamThrottled(time.Hour + time.Second), lo: time.Hour, hi: time.Hour + time.Second},
		{name: "a day", attempt: 1, err: domain.UpstreamThrottled(24 * time.Hour), lo: time.Hour, hi: time.Hour + time.Second},
		{name: "another error", attempt: 1, err: errors.New("temporary"), lo: 5 * time.Second, hi: 6 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := leaseStore(0)
			w := leaseWorker(s, leaseTestStage{func(context.Context) error { return fmt.Errorf("embed_stage: %w", tc.err) }}, 1)
			w.opts.MaxAttempts = 20
			w.process(t.Context(), domain.Job{Document: domain.Document{ID: "doc", Content: "text"}, Attempts: tc.attempt})
			leaseEvent(t, s, "retry")
			s.mu.Lock()
			defer s.mu.Unlock()
			require.GreaterOrEqual(t, s.delay, tc.lo)
			require.LessOrEqual(t, s.delay, tc.hi)
		})
	}
}

func TestThrottledRetryAddsTheJitterAfterTheWait(t *testing.T) {
	// A jitter that was part of the maximum would sometimes give the bare wait.
	wait := 10 * time.Minute
	var below, above int
	for range 200 {
		s := leaseStore(0)
		w := leaseWorker(s, throttledStage(wait), 1)
		w.process(t.Context(), domain.Job{Document: domain.Document{ID: "doc", Content: "text"}, Attempts: 1})
		leaseEvent(t, s, "retry")
		s.mu.Lock()
		require.GreaterOrEqual(t, s.delay, wait)
		if s.delay == wait {
			below++
		} else {
			above++
		}
		s.mu.Unlock()
	}
	require.Less(t, below, 10, "the jitter is added on top of the wait")
	require.Positive(t, above)
}

func TestThrottledLastAttemptFailsWithoutDelay(t *testing.T) {
	s := leaseStore(0)
	w := leaseWorker(s, throttledStage(time.Hour), 1)
	w.process(t.Context(), domain.Job{Document: domain.Document{ID: "doc", Content: "text"}, Attempts: 5})
	leaseEvent(t, s, "failed")
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Zero(t, s.delay, "the last attempt records no retry")
}

func TestThrottledAttemptEndedByShutdownRecordsNoRetry(t *testing.T) {
	s := leaseStore(0)
	ctx, cancel := context.WithCancel(t.Context())
	w := leaseWorker(s, leaseTestStage{func(context.Context) error {
		cancel()
		return fmt.Errorf("embed_stage: %w", domain.UpstreamThrottled(time.Hour))
	}}, 1)
	w.process(ctx, domain.Job{Document: domain.Document{ID: "doc", Content: "text"}, Attempts: 1})
	leaseEvent(t, s, "released")
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Zero(t, s.delay, "the wait is not stored when the job is given back")
}

func TestRetryWritesOneLineAndCarriesTheProviderWait(t *testing.T) {
	const documentID = "11111111-2222-4333-8444-555555555555"
	tests := []struct {
		name     string
		wait     time.Duration
		redact   bool
		wantWait bool
	}{
		{name: "wait", wait: 10 * time.Minute, wantWait: true},
		{name: "wait with redaction", wait: 10 * time.Minute, redact: true, wantWait: true},
		{name: "no wait"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			s := leaseStore(0)
			w := leaseWorker(s, throttledStage(tc.wait), 1)
			w.opts.RedactTelemetry = tc.redact
			w.process(t.Context(), domain.Job{Document: domain.Document{ID: documentID, Content: "text"}, Attempts: 2})
			leaseEvent(t, s, "retry")
			var lines []map[string]any
			for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
				var record map[string]any
				if line == "" || json.Unmarshal([]byte(line), &record) != nil {
					continue
				}
				if record["level"] == "WARN" || record["level"] == "ERROR" {
					lines = append(lines, record)
				}
			}
			require.Len(t, lines, 1, "a retry has one line, with or without a provider wait")
			line := lines[0]
			require.Equal(t, "WARN", line["level"])
			require.EqualValues(t, 2, line["attempt"])
			s.mu.Lock()
			require.EqualValues(t, s.delay.Milliseconds(), line["delay_ms"])
			s.mu.Unlock()
			if tc.wantWait {
				require.EqualValues(t, tc.wait.Milliseconds(), line["provider_wait_ms"])
			} else {
				require.NotContains(t, line, "provider_wait_ms")
			}
			if tc.redact {
				require.NotContains(t, line, "document_id")
				require.NotContains(t, logs.String(), documentID)
				return
			}
			require.Equal(t, documentID, line["document_id"])
		})
	}
}

// hourlyQuota accepts limit requests in each window and refuses the others with the
// wait until the next window.
type hourlyQuota struct {
	mu            sync.Mutex
	limit, used   int
	window        time.Duration
	start         time.Time
	sent, allowed int
}

func (q *hourlyQuota) Embed(context.Context, string) ([]float32, error) {
	time.Sleep(20 * time.Millisecond)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sent++
	for time.Since(q.start) >= q.window {
		q.start, q.used = q.start.Add(q.window), 0
	}
	if q.used >= q.limit {
		wait := (q.window - time.Since(q.start) + time.Second - 1).Truncate(time.Second)
		return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(wait))
	}
	q.used++
	q.allowed++
	return []float32{1, 0}, nil
}
func (*hourlyQuota) EmbedBatch(context.Context, []string) ([][]float32, error) { return nil, nil }
func (*hourlyQuota) ModelID() string                                           { return "m" }
func (*hourlyQuota) Dimensions() int                                           { return 2 }

// scheduleStore keeps one job and applies the delay of every retry on the clock.
type scheduleStore struct {
	*leaseTestStore
	mu       sync.Mutex
	begin    time.Time
	next     time.Time
	state    string
	attempts int
	ended    time.Duration
}

func (s *scheduleStore) ClaimJob(_ context.Context, owner string, _ time.Duration, _ int) (*domain.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != "pending" || s.next.After(time.Now()) {
		return nil, nil
	}
	s.state = "running"
	s.attempts++
	return &domain.Job{Document: domain.Document{ID: "doc", Content: "text"}, Attempts: s.attempts, LeaseOwner: owner}, nil
}

func (s *scheduleStore) finish(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.ended = state, time.Since(s.begin)
}

func (s *scheduleStore) CompleteJob(context.Context, domain.Job, []domain.Chunk, domain.IndexObservation) (bool, error) {
	s.finish("completed")
	return true, nil
}

func (s *scheduleStore) FailJob(context.Context, domain.Job, string) error {
	s.finish("failed")
	return nil
}

func (s *scheduleStore) RetryJob(_ context.Context, _ domain.Job, d time.Duration, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.next = "pending", time.Now().Add(d)
	return nil
}

type fixedChunks struct{ n int }

func (fixedChunks) ID() pipeline.StageID { return "chunks" }
func (c fixedChunks) Run(_ context.Context, ic *pipeline.IngestContext) error {
	ic.Chunks = nil
	for i := range c.n {
		ic.Chunks = append(ic.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprint("c", i)), Index: i, Text: "t"})
	}
	return nil
}

func TestHourlyQuotaCompletesTheDocument(t *testing.T) {
	tests := []struct {
		name         string
		window       time.Duration
		wantState    string
		wantAttempts int
		wantEnd      time.Duration
		wantEmbedded int
	}{
		{name: "hourly quota used up", window: time.Hour, wantState: "completed", wantAttempts: 2, wantEnd: time.Hour, wantEmbedded: 20},
		{name: "daily quota used up", window: 24 * time.Hour, wantState: "failed", wantAttempts: 5, wantEnd: 4 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				quota := &hourlyQuota{limit: 1000, used: 1000, window: tc.window, start: time.Now()}
				s := &scheduleStore{leaseTestStore: leaseStore(0), begin: time.Now(), next: time.Now(), state: "pending"}
				w := New(s, []pipeline.Stage{fixedChunks{20}, pipeline.NewEmbedStage(quota, 10)}, nil,
					Options{Owner: "w", Workers: 2, MaxAttempts: 5, Lease: 30 * time.Second, PollInterval: time.Second, JobTimeout: 15 * time.Minute})
				w.Start(t.Context())
				for {
					time.Sleep(time.Minute)
					s.mu.Lock()
					open := s.state == "pending" || s.state == "running"
					elapsed := time.Since(s.begin)
					s.mu.Unlock()
					if !open || elapsed > 30*time.Hour {
						break
					}
				}
				w.Shutdown()
				s.mu.Lock()
				defer s.mu.Unlock()
				require.Equal(t, tc.wantState, s.state)
				require.Equal(t, tc.wantAttempts, s.attempts)
				require.GreaterOrEqual(t, s.ended, tc.wantEnd)
				require.Less(t, s.ended, tc.wantEnd+time.Minute)
				require.Equal(t, tc.wantEmbedded, quota.allowed)
			})
		})
	}
}
