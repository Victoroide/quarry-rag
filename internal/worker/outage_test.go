package worker

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// queuedJob is one row of the queue, with the document state that belongs to it.
type queuedJob struct {
	id, tenant             string
	attempts, tries        int
	running, read          bool
	leaseUntil             time.Time
	created, updated, next time.Time
	state, reason          string
	finished               time.Time
}

// scan reports whether the job still needs text detection.
func (j *queuedJob) scan() bool { return strings.HasPrefix(j.id, "scan") && !j.read }

// queueStore follows the rules of the queue in PostgreSQL, on the clock of the test.
type queueStore struct {
	mu   sync.Mutex
	jobs []*queuedJob
}

func (s *queueStore) accept(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, id := range ids {
		s.jobs = append(s.jobs, &queuedJob{id: id, created: now, updated: now, next: now, state: "processing"})
	}
}

func (s *queueStore) ClaimJob(ctx context.Context, owner string, lease time.Duration, maxAttempts int) (*domain.Job, error) {
	return s.ClaimJobInScope(ctx, owner, lease, maxAttempts, "", false, false, false, domain.ClaimScope{Text: true, Detection: true})
}

func (s *queueStore) ClaimPDFProfilesForFixtureStore(ctx context.Context, owner string, lease time.Duration, maxAttempts int, _ string, text, mixed, layout bool) (*domain.Job, error) {
	return s.ClaimJobInScope(ctx, owner, lease, maxAttempts, "", text, mixed, layout, domain.ClaimScope{Text: true, Detection: true})
}

func (s *queueStore) ClaimJobInScope(_ context.Context, owner string, lease time.Duration, _ int, _ string, text, _, _ bool, scope domain.ClaimScope) (*domain.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var ready *queuedJob
	for _, j := range s.jobs {
		due := !j.running && !j.next.After(now) || j.running && !j.leaseUntil.After(now)
		allowed := scope.Text
		if j.scan() {
			allowed = scope.Detection
		}
		if scope.Kind == domain.ClaimScans && !j.scan() || scope.Kind == domain.ClaimTexts && j.scan() {
			continue
		}
		if j.state == "processing" && due && (text || !j.scan()) && (allowed || now.Sub(j.created) >= scope.MinAge) &&
			(ready == nil || cmp.Or(j.next.Compare(ready.next), j.created.Compare(ready.created)) < 0) {
			ready = j
		}
	}
	if ready == nil {
		return nil, nil
	}
	job := &domain.Job{Document: domain.Document{ID: domain.DocumentID(ready.id), Content: ready.id}, LeaseOwner: owner, Tenant: ready.tenant,
		Age: now.Sub(ready.created)}
	if ready.scan() {
		job.Document.TextSource, job.Document.S3Key = "ocr_pending", &ready.id
	}
	if !ready.running {
		job.LastWait = ready.next.Sub(ready.updated)
	}
	ready.attempts++
	ready.tries++
	ready.running, ready.leaseUntil, ready.updated = true, now.Add(lease), now
	job.Attempts = ready.attempts
	return job, nil
}

func (s *queueStore) change(job domain.Job, apply func(*queuedJob)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.id == string(job.Document.ID) {
			j.running, j.updated = false, time.Now()
			apply(j)
		}
	}
}

func (s *queueStore) HeartbeatJob(_ context.Context, job domain.Job, lease time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.id == string(job.Document.ID) {
			j.leaseUntil = time.Now().Add(lease)
		}
	}
	return true, nil
}

func (s *queueStore) CompleteJob(_ context.Context, job domain.Job, _ []domain.Chunk, _ domain.IndexObservation) (bool, error) {
	s.change(job, func(j *queuedJob) { j.state, j.finished = "completed", time.Now() })
	return true, nil
}

func (s *queueStore) RetryJob(_ context.Context, job domain.Job, delay time.Duration, reason string) error {
	s.change(job, func(j *queuedJob) { j.next, j.reason = time.Now().Add(delay), reason })
	return nil
}

func (s *queueStore) PostponeJob(_ context.Context, job domain.Job, delay time.Duration, reason string) error {
	s.change(job, func(j *queuedJob) { j.next, j.reason = time.Now().Add(delay), reason; j.attempts-- })
	return nil
}

func (s *queueStore) FailJob(_ context.Context, job domain.Job, reason string) error {
	s.change(job, func(j *queuedJob) { j.state, j.reason, j.finished = "failed", reason, time.Now() })
	return nil
}

func (s *queueStore) ReleaseJob(_ context.Context, job domain.Job) error {
	s.change(job, func(j *queuedJob) { j.next = time.Now(); j.attempts-- })
	return nil
}

func (s *queueStore) StoreOCRText(_ context.Context, job domain.Job, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.id == string(job.Document.ID) {
			j.read = true
		}
	}
	return nil
}

func (s *queueStore) IngestJobQueue(context.Context) (metrics.JobQueue, error) {
	return metrics.JobQueue{Known: true, Pending: int64(s.count("processing"))}, nil
}

func (s *queueStore) count(state string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, j := range s.jobs {
		if j.state == state {
			n++
		}
	}
	return n
}

// mostAttempts returns the highest number of counted attempts of the documents that wait.
func (s *queueStore) mostAttempts() (most int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.state == "processing" && !j.running {
			most = max(most, j.attempts)
		}
	}
	return most
}

// slowest returns the longest time from the acceptance of a document to its end, or until now.
func (s *queueStore) slowest(prefix string) (most time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if !strings.HasPrefix(j.id, prefix) {
			continue
		}
		end := j.finished
		if j.state == "processing" {
			end = time.Now()
		}
		most = max(most, end.Sub(j.created))
	}
	return most
}

func (s *queueStore) job(id string) queuedJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.jobs[slices.IndexFunc(s.jobs, func(j *queuedJob) bool { return j.id == id })]
}

// servers stands for the embedding server and the vector store. Its answers can change at any time.
type servers struct {
	mu       sync.Mutex
	embed    func(ctx context.Context, text string) error
	upsert   func(ctx context.Context, text string) error
	requests int
}

func (s *servers) set(embed, upsert func(context.Context, string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embed, s.upsert = embed, upsert
}

func (s *servers) sent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func (s *servers) Embed(ctx context.Context, text string) ([]float32, error) {
	s.mu.Lock()
	embed := s.embed
	s.requests++
	s.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	if embed != nil {
		if err := embed(ctx, text); err != nil {
			return nil, err
		}
	}
	return []float32{1}, nil
}

type chunkOnce struct{}

func (chunkOnce) ID() pipeline.StageID { return pipeline.StageChunk }
func (chunkOnce) Run(_ context.Context, ic *pipeline.IngestContext) error {
	if strings.HasPrefix(ic.RawText, "unreadable") {
		return domain.Permanent(errors.New("unreadable document"))
	}
	ic.Chunks = []domain.Chunk{{ID: "c", DocumentID: ic.DocumentID, Text: ic.RawText}}
	return nil
}

type storeVectors struct{ *servers }

func (storeVectors) ID() pipeline.StageID { return pipeline.StagePersist }
func (s storeVectors) Run(ctx context.Context, ic *pipeline.IngestContext) error {
	s.mu.Lock()
	upsert := s.upsert
	s.mu.Unlock()
	if upsert != nil {
		return upsert(ctx, ic.RawText)
	}
	return nil
}

func refusedConnection(context.Context, string) error {
	return outage.KeepStatus(errors.New("openai: HTTP request failed: connection refused"), 503)
}

func outageWorker(store *queueStore, s *servers, limit time.Duration) *Worker {
	return New(store, []pipeline.Stage{chunkOnce{}, pipeline.NewEmbedStage(s, 4), storeVectors{s}}, nil,
		Options{Owner: "w", Workers: 2, MaxAttempts: 5, OutageLimit: limit, Metrics: metrics.NewService(nil)})
}

// begin starts workers half a second before the test looks, because they look for documents on their full second.
func begin(t *testing.T, workers ...*Worker) {
	t.Helper()
	for _, w := range workers {
		w.Start(t.Context())
		t.Cleanup(w.Shutdown)
	}
	time.Sleep(500 * time.Millisecond)
}

func documents(n int) []string { return numbered("doc", n) }

func numbered(name string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-%03d", name, i)
	}
	return ids
}

// writtenLines collects the log from INFO on, as the default of the service shows it.
func writtenLines(t *testing.T) func(message string) []string {
	t.Helper()
	var mu sync.Mutex
	var buffer bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buffer.Write(p)
	}), nil)))
	return func(message string) (found []string) {
		mu.Lock()
		defer mu.Unlock()
		for line := range strings.Lines(buffer.String()) {
			if strings.Contains(line, message) {
				found = append(found, line)
			}
		}
		return found
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

const waitLine = "ingestion waits for a server that is away"

func storeAway(context.Context, string) error {
	return status.Error(codes.Unavailable, "connection refused")
}

func TestDocumentsWaitWhileAServerIsAway(t *testing.T) {
	for _, tt := range []struct {
		name, server  string
		embed, upsert func(context.Context, string) error
		// back is the time in which all documents are done after the server is back.
		back time.Duration
	}{
		{"embedding server refuses the connection", "embedding", refusedConnection, nil, 2 * time.Minute},
		{"embedding server does not answer", "embedding", func(ctx context.Context, _ string) error {
			request, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			<-request.Done()
			return outage.Unanswered(ctx, request.Err())
		}, nil, 2 * time.Minute},
		{"embedding server answers 503", "embedding", func(context.Context, string) error {
			return outage.KeepStatus(fmt.Errorf("openai: HTTP status 503: %w", domain.UpstreamThrottled(0)), 503)
		}, nil, 2 * time.Minute},
		{"vector store", "storage", nil, storeAway, 6 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines := writtenLines(t)
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				s.set(tt.embed, tt.upsert)
				store.accept(documents(200)...)
				w := outageWorker(store, s, 24*time.Hour)
				begin(t, w)
				time.Sleep(30 * time.Minute)
				require.Equal(t, 200, store.count("processing"))
				require.Zero(t, store.mostAttempts())
				require.Less(t, s.sent(), 100, "the queue is not tried document by document")
				require.EqualValues(t, 1, w.opts.Metrics.IngestPaused.Load())

				outageLines := lines(waitLine)
				require.Greater(t, len(outageLines), 15, "the log names the outage about every minute")
				require.Contains(t, outageLines[0], "documents=")
				var last time.Time
				for _, line := range outageLines {
					require.Contains(t, line, "server="+tt.server)
					stamp, _, _ := strings.Cut(strings.TrimPrefix(line, "time="), " ")
					at, err := time.Parse(time.RFC3339, stamp)
					require.NoError(t, err)
					require.GreaterOrEqual(t, at.Sub(last), outageLogInterval)
					last = at
				}
				require.LessOrEqual(t, len(lines("attempt")), 1, "one line stands for all documents")
				require.LessOrEqual(t, len(lines("limits the rate")), 7, "the first attempts wait for a minute before the queue does")
				require.Empty(t, lines("level=ERROR"))

				s.set(nil, nil)
				time.Sleep(tt.back)
				require.Equal(t, 200, store.count("completed"))
				require.Len(t, lines("the server answers again"), 1)
				require.Zero(t, w.opts.Metrics.IngestPaused.Load())
			})
		})
	}
}

// After an outage, the last documents can be completed by another replica, or be deleted. The gauge of a replica that
// gets no more of them must not keep the alert alive.
func TestAPauseEndsWhenNoDocumentIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(nil, storeAway)
		store.accept(documents(2)...)
		w := outageWorker(store, s, 24*time.Hour)
		paused := &w.opts.Metrics.IngestPaused
		begin(t, w)
		time.Sleep(30 * time.Minute)
		require.EqualValues(t, 1, paused.Load(), "the documents are tried again and again")

		for _, id := range documents(2) {
			store.change(domain.Job{Document: domain.Document{ID: domain.DocumentID(id)}}, func(j *queuedJob) { j.state = "deleted" })
		}
		time.Sleep(12 * time.Minute)
		require.Zero(t, paused.Load())

		store.accept("late")
		time.Sleep(2 * time.Second)
		require.EqualValues(t, 1, paused.Load(), "the vector store is still away, and the next miss shows it")
		s.set(nil, nil)
		time.Sleep(time.Minute)
		require.Equal(t, 1, store.count("completed"))
		require.Zero(t, paused.Load())
	})
}

func TestTwoOfThreeRequestsDecideTheCheck(t *testing.T) {
	for answers, want := range map[string]struct{ there, steady bool }{
		"+++": {true, true}, "++-": {true, false}, "+-+": {true, false}, "-++": {true, false},
		"--": {}, "-+-": {}, "+--": {},
	} {
		sent := 0
		s := service{check: func(ctx context.Context) error {
			sent++
			if answers[sent-1] == '-' {
				return refusedConnection(ctx, "")
			}
			return nil
		}}
		steady, err := s.ask(t.Context())
		require.Equal(t, want.there, err == nil, answers)
		require.Equal(t, want.steady, steady, answers)
		require.Len(t, answers, sent)
	}
}

func TestMissesBesideATrialDoNotProlongThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := service{missed: true}
		for range 10 {
			paused, _ := s.pause(0)
			require.True(t, paused)
		}
		require.Equal(t, firstRetryDelay, s.wait, "ten documents failed together")
		time.Sleep(2 * firstRetryDelay)
		s.pause(0)
		require.Equal(t, 2*firstRetryDelay, s.wait)
	})
}

func TestAStoreErrorDuringTheDetectionIsNoOutageOfIt(t *testing.T) {
	w := outageWorker(&queueStore{}, &servers{}, time.Hour)
	require.Same(t, &w.storage, w.detectionOr(&w.storage, fmt.Errorf("store text: %w", domain.ErrStoreUnreachable)))
	require.Same(t, &w.detection, w.detectionOr(&w.storage, storeAway(t.Context(), "")))
}

func TestTheWaitOfADocumentGrowsToFiveMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(nil, storeAway)
		store.accept("doc")
		begin(t, outageWorker(store, s, 24*time.Hour))
		var waits []time.Duration
		for tries := 1; tries <= 9; tries++ {
			for store.job("doc").tries < tries || store.job("doc").running {
				time.Sleep(100 * time.Millisecond)
			}
			job := store.job("doc")
			require.Zero(t, job.attempts, "the attempt does not count")
			waits = append(waits, job.next.Sub(job.updated))
		}
		for i, least := range []int{5, 10, 20, 40, 80, 160, 200, 200, 200} {
			require.GreaterOrEqual(t, waits[i], time.Duration(least)*time.Second, "wait %d", i)
			require.LessOrEqual(t, waits[i], maxRetryDelay, "wait %d", i)
			if i > 0 && waits[i-1] < maxRetryDelay/2 {
				require.GreaterOrEqual(t, waits[i], 2*waits[i-1], "wait %d", i)
			}
		}
	})
}

// detector is a text detection that is away until it is set to answer.
type detector struct {
	answers atomic.Bool
	calls   atomic.Int64
}

func (d *detector) Extract(context.Context, domain.Job) (string, error) {
	d.calls.Add(1)
	time.Sleep(2 * time.Second)
	if d.answers.Load() {
		return "text of a scan", nil
	}
	return "", status.Error(codes.Unavailable, "connection refused")
}

func TestOnlyScansWaitForTextDetection(t *testing.T) {
	for _, scans := range []int{1, 20} {
		t.Run(fmt.Sprint(scans), func(t *testing.T) {
			lines := writtenLines(t)
			synctest.Test(t, func(t *testing.T) {
				store, s, d := &queueStore{}, &servers{}, &detector{}
				store.accept(numbered("scan", scans)...)
				w := outageWorker(store, s, 24*time.Hour)
				w.opts.OCR = d
				begin(t, w)
				for i := range 720 {
					time.Sleep(10 * time.Second)
					store.accept(fmt.Sprintf("text-%d", i))
				}
				time.Sleep(4 * time.Second)
				require.Equal(t, 720, store.count("completed"))
				require.Less(t, store.slowest("text"), 4*time.Second, "at most one trial is before it")
				require.Equal(t, scans, store.count("processing"))
				require.Zero(t, store.mostAttempts(), "a completed text is no answer of the detection")
				require.Contains(t, lines(waitLine)[0], "server=text_detection")

				d.answers.Store(true)
				time.Sleep(6 * time.Minute)
				require.Equal(t, 720+scans, store.count("completed"))
				require.Len(t, lines("the server answers again"), 1)
			})
		})
	}
}

func TestScansAreReadWhileTheEmbeddingServerIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s, d := &queueStore{}, &servers{}, &detector{}
		s.set(refusedConnection, nil)
		d.answers.Store(true)
		store.accept(documents(20)...)
		store.accept(numbered("scan", 20)...)
		w := outageWorker(store, s, 24*time.Hour)
		w.opts.OCR = d
		begin(t, w)
		time.Sleep(5 * time.Minute)
		require.EqualValues(t, 20, d.calls.Load(), "the detection does not need the embedding server")
		time.Sleep(time.Hour)
		require.Zero(t, store.mostAttempts())
		s.set(nil, nil)
		time.Sleep(6 * time.Minute)
		require.Equal(t, 40, store.count("completed"))
		require.EqualValues(t, 20, d.calls.Load(), "no page is read twice")
	})
}

func TestSingleFailuresDoNotPauseTheQueue(t *testing.T) {
	everyFiftieth := func(away error) func(context.Context, string) error {
		var requests atomic.Int64
		return func(context.Context, string) error {
			time.Sleep(490 * time.Millisecond)
			if requests.Add(1)%50 == 0 {
				return away
			}
			return nil
		}
	}
	for name, set := range map[string]func(*servers){
		"embedding server": func(s *servers) {
			s.set(everyFiftieth(outage.KeepStatus(errors.New("openai: HTTP status 502"), 502)), nil)
		},
		"vector store": func(s *servers) { s.set(nil, everyFiftieth(storeAway(context.Background(), ""))) },
	} {
		t.Run(name, func(t *testing.T) {
			lines := writtenLines(t)
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				set(s)
				store.accept(documents(1000)...)
				begin(t, outageWorker(store, s, 24*time.Hour))
				// Two workers need about 255 seconds for 1000 documents, and one of twenty failures a second more.
				time.Sleep(5 * time.Minute)
				require.Equal(t, 1000, store.count("completed"))
				require.Empty(t, lines(waitLine))
				require.NotEmpty(t, lines("ingestion attempt"), "each failure has its line")
			})
		})
	}
}

func TestOwnErrorsCountWhileOthersWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(refusedConnection, nil)
		store.accept(documents(20)...)
		begin(t, outageWorker(store, s, 24*time.Hour))
		time.Sleep(10 * time.Minute)
		store.accept("unreadable-1", "unreadable-2")

		// The server is back and refuses the content of one document.
		s.set(func(_ context.Context, text string) error {
			if text == "refused" {
				return domain.RefusedEmbeddingInput(errors.New("openai: HTTP status 400"))
			}
			return nil
		}, nil)
		store.accept("refused")
		time.Sleep(6 * time.Minute)
		for _, id := range []string{"refused", "unreadable-1", "unreadable-2"} {
			job := store.job(id)
			require.Equal(t, "failed", job.state, id)
			require.Equal(t, 1, job.attempts, id)
		}
		require.Contains(t, store.job("refused").reason, "openai: HTTP status 400")
		require.Equal(t, 20, store.count("completed"))
	})
}

func TestErrorsThatAreNoOutageCount(t *testing.T) {
	for name, tt := range map[string]struct {
		err   error
		tries int
	}{
		"wrong key":           {domain.RejectedEmbedding(errors.New("openai: HTTP status 401")), 5},
		"unknown model":       {domain.RejectedEmbedding(errors.New("openai: HTTP status 404")), 5},
		"too large":           {domain.RefusedEmbeddingInput(errors.New("openai: HTTP status 413")), 1},
		"internal error":      {domain.ModelFailed(errors.New("openai: HTTP status 500")), 5},
		"long limit":          {domain.UpstreamThrottled(3 * time.Minute), 5},
		"missing credentials": {domain.CredentialsUnavailable(errors.New("no credentials")), 5},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				s.set(func(context.Context, string) error { return tt.err }, nil)
				store.accept("doc")
				begin(t, outageWorker(store, s, 24*time.Hour))
				time.Sleep(time.Hour)
				require.Equal(t, "failed", store.job("doc").state)
				require.Equal(t, tt.tries, store.job("doc").attempts)
				require.Equal(t, tt.tries, store.job("doc").tries)
			})
		})
	}
}

func TestDocumentsFailAfterTheOutageLimit(t *testing.T) {
	for name, set := range map[string]func(*servers){
		"embedding server": func(s *servers) { s.set(refusedConnection, nil) },
		"vector store":     func(s *servers) { s.set(nil, storeAway) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				set(s)
				store.accept(documents(50)...)
				store.accept(numbered("scan", 5)...)
				w := outageWorker(store, s, 2*time.Hour)
				w.opts.OCR = &detector{}
				begin(t, w)
				// Newer documents keep coming, and they must not hold up the end of the old ones.
				time.Sleep(15 * time.Minute)
				for i := range 20 {
					time.Sleep(5 * time.Minute)
					store.accept(fmt.Sprintf("new-%d", i))
				}
				time.Sleep(4 * time.Minute)
				require.Zero(t, store.count("failed"))
				require.Zero(t, store.mostAttempts())
				time.Sleep(11 * time.Minute)
				require.Equal(t, 55, store.count("failed"))
				require.Equal(t, 20, store.count("processing"))
				job := store.job("doc-007")
				require.Equal(t, 5, job.attempts)
				require.Contains(t, job.reason, "connection refused")
			})
		})
	}
}

func TestOutageLimitZeroCountsEveryAttempt(t *testing.T) {
	lines := writtenLines(t)
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(refusedConnection, nil)
		store.accept(documents(30)...)
		begin(t, outageWorker(store, s, 0))
		time.Sleep(90 * time.Second)
		require.Equal(t, 30, store.count("failed"))
		require.Equal(t, 150, s.sent(), "five attempts for each document and no other request")
		require.Len(t, lines("retry scheduled"), 120)
		require.Empty(t, lines("server that is away"))
	})
}

func TestARestartDuringAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(refusedConnection, nil)
		store.accept(documents(200)...)
		for range 6 {
			w := outageWorker(store, s, 24*time.Hour)
			begin(t, w)
			time.Sleep(5 * time.Minute)
			w.Shutdown()
			require.Zero(t, store.count("failed"))
			for _, id := range documents(200) {
				require.False(t, store.job(id).running, "a document that waits holds no claim")
				require.Zero(t, store.job(id).attempts)
			}
		}
		// Two replicas start, and the server comes back while both wait.
		begin(t, outageWorker(store, s, 24*time.Hour), outageWorker(store, s, 24*time.Hour))
		time.Sleep(20 * time.Minute)
		s.set(nil, nil)
		time.Sleep(6 * time.Minute)
		require.Equal(t, 200, store.count("completed"))
	})
}

func TestAStopDoesNotWaitForTheCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		}, nil)
		w := outageWorker(store, s, 24*time.Hour)
		w.pause(t.Context(), &w.embedding, errors.New("away"))
		begin(t, w)
		time.Sleep(10 * time.Second)
		require.Equal(t, 1, s.sent(), "the check waits for its answer")
		stopped := time.Now()
		w.Shutdown()
		require.Less(t, time.Since(stopped), time.Second)
	})
}

func TestTheCheckCountsAsACallOfTheModelServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(func(ctx context.Context, text string) error {
			metrics.FromContext(ctx).ModelCalls.WithLabelValues(metrics.PurposeEmbedding, metrics.ModelConfigured, "failed").Inc()
			return refusedConnection(ctx, text)
		}, nil)
		store.accept(documents(20)...)
		w := outageWorker(store, s, 24*time.Hour)
		begin(t, w)
		time.Sleep(30 * time.Minute)
		var text strings.Builder
		require.NoError(t, w.opts.Metrics.Registry.WriteText(&text))
		_, calls, found := strings.Cut(text.String(), `quarry_model_calls_total{purpose="embedding",model="configured",result="failed"} `)
		require.True(t, found, text.String())
		calls, _, _ = strings.Cut(calls, "\n")
		require.Equal(t, strconv.Itoa(s.sent()), calls, "the alert for the model server needs the calls of the whole outage")
	})
}

func TestTheEndOfTheJobTimeCounts(t *testing.T) {
	for name, set := range map[string]func(*servers){
		"embedding": func(s *servers) {
			s.set(func(ctx context.Context, _ string) error {
				<-ctx.Done()
				return outage.Unanswered(ctx, ctx.Err())
			}, nil)
		},
		"vector store": func(s *servers) {
			s.set(nil, func(ctx context.Context, _ string) error {
				<-ctx.Done()
				return status.FromContextError(ctx.Err()).Err()
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				set(s)
				store.accept("large")
				w := outageWorker(store, s, 24*time.Hour)
				w.embedding.check = func(context.Context) error { return nil }
				begin(t, w)
				time.Sleep(3 * time.Hour)
				require.Equal(t, "failed", store.job("large").state)
				require.Equal(t, 5, store.job("large").attempts)
			})
		})
	}
}

func TestTheOutageLineHidesTheErrorOfATenant(t *testing.T) {
	for tenant, visible := range map[string]bool{"": true, "tenant": false} {
		t.Run("tenant="+tenant, func(t *testing.T) {
			lines := writtenLines(t)
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				s.set(refusedConnection, nil)
				store.accept("doc")
				store.jobs[0].tenant = tenant
				begin(t, outageWorker(store, s, 24*time.Hour))
				found := lines(waitLine)
				require.Len(t, found, 1)
				require.Contains(t, found[0], "server=embedding")
				require.Equal(t, visible, strings.Contains(found[0], "openai: HTTP request failed"), found[0])
			})
		})
	}
}

func TestTheAskedWaitHoldsForTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(func(context.Context, string) error {
			return outage.KeepStatus(domain.UpstreamThrottled(10*time.Minute), 503)
		}, nil)
		store.accept(documents(10)...)
		begin(t, outageWorker(store, s, 24*time.Hour))
		sent := s.sent()
		time.Sleep(9 * time.Minute)
		require.Equal(t, sent, s.sent(), "the server asked for ten minutes")
	})
}

// crashes is a server that "bad" stops for ten seconds. Requests in flight then lose their connection.
type crashes struct {
	mu    sync.Mutex
	until time.Time
	count int
}

func (c *crashes) embed(_ context.Context, text string) error {
	down := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return time.Now().Before(c.until)
	}
	lost := outage.KeepStatus(errors.New("openai: HTTP request failed: connection closed by the server"), 503)
	if down() {
		return lost
	}
	if text == "bad" {
		c.mu.Lock()
		c.until = time.Now().Add(10 * time.Second)
		c.count++
		c.mu.Unlock()
		return lost
	}
	time.Sleep(500 * time.Millisecond)
	if down() {
		return lost
	}
	return nil
}

func TestADocumentThatStopsAServerEndsAlone(t *testing.T) {
	for name, set := range map[string]func(*servers){
		"embedding server": func(s *servers) { s.set(new(crashes).embed, nil) },
		"vector store":     func(s *servers) { s.set(nil, new(crashes).embed) },
	} {
		for _, replicas := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/replicas=%d", name, replicas), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					store, s := &queueStore{}, &servers{}
					set(s)
					store.accept(documents(30)...)
					store.accept("bad")
					workers := make([]*Worker, replicas)
					for i := range workers {
						workers[i] = outageWorker(store, s, 24*time.Hour)
					}
					begin(t, workers...)
					for i := range 720 {
						time.Sleep(5 * time.Second)
						store.accept(fmt.Sprintf("later-%d", i))
					}
					bad := store.job("bad")
					require.Equal(t, "failed", bad.state)
					require.Equal(t, 5, bad.attempts)
					require.Less(t, bad.finished.Sub(bad.created), 45*time.Minute)
					require.Greater(t, bad.finished.Sub(bad.created), 150*time.Second, "the waits double, whether an attempt counts or not")
					time.Sleep(6 * time.Minute)
					require.Equal(t, 750, store.count("completed"), "no other document fails with it")
				})
			})
		}
	}
}

func TestABadDocumentAloneEndsAfterItsAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s, server := &queueStore{}, &servers{}, new(crashes)
		s.set(server.embed, nil)
		store.accept("bad")
		// Each attempt comes from another process.
		for store.count("processing") > 0 {
			w := outageWorker(store, s, 24*time.Hour)
			tries := store.job("bad").tries
			begin(t, w)
			for store.job("bad").tries == tries {
				time.Sleep(time.Second)
			}
			time.Sleep(3 * time.Second)
			w.Shutdown()
		}
		require.Equal(t, "failed", store.job("bad").state)
		require.Equal(t, 6, server.count, "only the first attempt does not count")
		require.Less(t, store.slowest("bad"), 15*time.Minute)
	})
}

// tooSlow never answers a bad document in time, and every other request at once.
func tooSlow(ctx context.Context, text string) error {
	if !strings.HasPrefix(text, "bad") {
		return nil
	}
	request, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	<-request.Done()
	return outage.Unanswered(ctx, request.Err())
}

func TestDocumentsThatAreTooSlowDelayNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s := &queueStore{}, &servers{}
		s.set(tooSlow, nil)
		store.accept(numbered("bad", 20)...)
		begin(t, outageWorker(store, s, 24*time.Hour))
		store.accept(documents(30)...)
		time.Sleep(15 * time.Minute)
		require.Equal(t, 20, store.count("failed"), "the server is there, so every attempt counts")
		require.Equal(t, 5, store.job("bad-000").attempts)
		require.Equal(t, 30, store.count("completed"))
		require.Less(t, store.slowest("doc"), 3*time.Minute, "two workers try the 20 documents once before")

		store.accept("bad-again")
		for i := range 10 {
			store.accept(fmt.Sprintf("late-%d", i))
			time.Sleep(time.Minute)
		}
		require.Less(t, store.slowest("late"), 2*time.Second)
	})
}

func TestAServerThatAnswersNowAndThenFailsNoDocument(t *testing.T) {
	for _, n := range []int{5, 200} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				var requests atomic.Int64
				s.set(func(ctx context.Context, text string) error {
					if requests.Add(1)%10 == 0 {
						return nil
					}
					return refusedConnection(ctx, text)
				}, nil)
				store.accept(documents(n)...)
				begin(t, outageWorker(store, s, 24*time.Hour))
				time.Sleep(30 * time.Minute)
				require.Zero(t, store.count("failed"))
				require.Zero(t, store.mostAttempts())
				s.set(nil, nil)
				time.Sleep(6 * time.Minute)
				require.Equal(t, n, store.count("completed"))
			})
		})
	}
}

func TestTheStartOfAnOutageCountsNothing(t *testing.T) {
	for name, away := range map[string]func(*servers){
		"embedding server": func(s *servers) { s.set(refusedConnection, nil) },
		"vector store":     func(s *servers) { s.set(nil, storeAway) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				store.accept(documents(50)...)
				begin(t, outageWorker(store, s, 24*time.Hour))
				time.Sleep(time.Minute)
				require.Equal(t, 50, store.count("completed"))
				away(s)
				store.accept("one", "two", "three")
				time.Sleep(10 * time.Minute)
				require.Zero(t, store.mostAttempts(), "the answers from before the outage say nothing about it")
			})
		})
	}
}

func TestDocumentsThatFailedTogetherAreTriedApart(t *testing.T) {
	for _, last := range []time.Duration{0, 40 * time.Second, maxRetryDelay} {
		least, most := maxRetryDelay, time.Duration(0)
		for range 2000 {
			delay := awayDelay(last)
			least, most = min(least, delay), max(most, delay)
		}
		require.LessOrEqual(t, most, maxRetryDelay)
		require.GreaterOrEqual(t, least, min(max(2*last, firstRetryDelay), 2*maxRetryDelay/3))
		require.Greater(t, most-least, least/3, "last wait %s", last)
	}
}

// refusing refuses a share of all requests at once and answers the others after a while.
func refusing(percent int, away func(context.Context, string) error, answer time.Duration) func(context.Context, string) error {
	var mu sync.Mutex
	random := rand.New(rand.NewPCG(1, uint64(percent))) //nolint:gosec // reproducible test data
	return func(ctx context.Context, text string) error {
		mu.Lock()
		refused := random.IntN(100) < percent
		mu.Unlock()
		if refused {
			return away(ctx, text)
		}
		select {
		case <-time.After(answer):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Whether an attempt counts here depends on chance, so one document may fail. None of 20,000 did in longer runs of each
// case. When each success of another document let a miss count, about 20 of 200 failed at the vector store with 70%.
func TestAServerThatRefusesSomeRequestsFailsNoDocument(t *testing.T) {
	for name, set := range map[string]func(*servers){
		"vector store, 50%":     func(s *servers) { s.set(nil, refusing(50, storeAway, 0)) },
		"vector store, 70%":     func(s *servers) { s.set(nil, refusing(70, storeAway, 0)) },
		"embedding server, 50%": func(s *servers) { s.set(refusing(50, refusedConnection, 0), nil) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s := &queueStore{}, &servers{}
				set(s)
				store.accept(documents(200)...)
				begin(t, outageWorker(store, s, 24*time.Hour))
				time.Sleep(time.Hour)
				s.set(nil, nil)
				time.Sleep(10 * time.Minute)
				require.LessOrEqual(t, store.count("failed"), 1)
				require.Zero(t, store.count("processing"))
			})
		})
	}
}

// Documents that stop the vector store do not keep each other waiting until the limit.
func TestSeveralDocumentsThatStopTheVectorStoreEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s, server := &queueStore{}, &servers{}, new(crashes)
		s.set(nil, func(ctx context.Context, text string) error {
			if strings.HasPrefix(text, "bad") {
				text = "bad"
			}
			return server.embed(ctx, text)
		})
		store.accept(numbered("bad", 3)...)
		begin(t, outageWorker(store, s, 24*time.Hour))
		for i := range 240 {
			time.Sleep(time.Minute)
			store.accept(fmt.Sprintf("later-%d", i))
		}
		time.Sleep(6 * time.Minute)
		require.Equal(t, 3, store.count("failed"))
		require.Equal(t, 240, store.count("completed"))
	})
}

func TestAttemptsThatEmbedFurtherChunksDoNotCount(t *testing.T) {
	run := func(t *testing.T, embed func(context.Context, string) error, check func(*incarnationStore)) {
		synctest.Test(t, func(t *testing.T) {
			store, s := &incarnationStore{queueStore: &queueStore{}}, &servers{}
			s.set(embed, nil)
			store.accept("doc")
			begin(t, New(store, []pipeline.Stage{manyChunks(100), pipeline.NewEmbedStage(s, 4), storeVectors{s}}, nil,
				Options{Owner: "w", Workers: 2, MaxAttempts: 5, OutageLimit: 24 * time.Hour, Metrics: metrics.NewService(nil)}))
			time.Sleep(6 * time.Hour)
			check(store)
		})
	}
	t.Run("the server refuses some requests", func(t *testing.T) {
		run(t, refusing(20, refusedConnection, 200*time.Millisecond), func(store *incarnationStore) {
			require.Equal(t, "completed", store.job("doc").state)
			require.Greater(t, store.job("doc").tries, 5)
		})
	})
	t.Run("a chunk stops the server", func(t *testing.T) {
		server := new(crashes)
		run(t, func(ctx context.Context, text string) error {
			if text == "doc 50" {
				text = "bad"
			}
			return server.embed(ctx, text)
		}, func(store *incarnationStore) {
			require.Equal(t, "failed", store.job("doc").state)
			require.LessOrEqual(t, store.job("doc").tries, 10, "attempts without a further chunk count")
		})
	})
	t.Run("a chunk stops the server after answers to others", func(t *testing.T) {
		server := new(crashes)
		run(t, func(ctx context.Context, text string) error {
			if text == "doc 0" {
				time.Sleep(600 * time.Millisecond)
				text = "bad"
			}
			return server.embed(ctx, text)
		}, func(store *incarnationStore) {
			require.Equal(t, "failed", store.job("doc").state)
			require.LessOrEqual(t, server.count, 10, "the server does not stop again for every few chunks")
		})
	})
}

// largeVectors gives 100 embeddings a size of 80 MiB, which is more than the server keeps between two attempts.
type largeVectors struct{ *servers }

func (l largeVectors) Embed(ctx context.Context, text string) ([]float32, error) {
	vector, err := l.servers.Embed(ctx, text)
	if err != nil {
		return nil, err
	}
	return append(make([]float32, 0, 200<<10), vector...), nil
}

// Each attempt of such a document embeds the same rest again, so this must not keep it from failing.
func TestADocumentAboveTheMemoryLimitThatStopsAServerEnds(t *testing.T) {
	for name, server := range map[string]func(*crashes, context.Context) error{
		"the server is away after it": func(c *crashes, ctx context.Context) error { return c.embed(ctx, "bad") },
		"another replica answers at once": func(c *crashes, ctx context.Context) error {
			c.count++
			return refusedConnection(ctx, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, s, stops := &incarnationStore{queueStore: &queueStore{}}, &servers{}, new(crashes)
				s.set(func(ctx context.Context, text string) error {
					if text == "doc 99" {
						return server(stops, ctx)
					}
					return stops.embed(ctx, text)
				}, nil)
				store.accept("doc")
				begin(t, New(store, []pipeline.Stage{manyChunks(100), pipeline.NewEmbedStage(largeVectors{s}, 4), storeVectors{s}}, nil,
					Options{Owner: "w", Workers: 2, MaxAttempts: 5, OutageLimit: 24 * time.Hour, Metrics: metrics.NewService(nil)}))
				time.Sleep(time.Hour)
				require.Equal(t, "failed", store.job("doc").state)
				require.LessOrEqual(t, stops.count, 10)
			})
		})
	}
}

func TestADocumentAboveTheMemoryLimitCompletesInItsSecondAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, s, server := &incarnationStore{queueStore: &queueStore{}}, &servers{}, &limitedServer{left: 90}
		s.set(server.embed, nil)
		store.accept("doc")
		begin(t, New(store, []pipeline.Stage{manyChunks(100), pipeline.NewEmbedStage(largeVectors{s}, 4), storeVectors{s}}, nil,
			Options{Owner: "w", Workers: 2, MaxAttempts: 5, JobTimeout: time.Minute, OutageLimit: 24 * time.Hour, Metrics: metrics.NewService(nil)}))
		time.Sleep(time.Minute)
		server.asked()
		server.allow(100)
		time.Sleep(10 * time.Second)
		require.Equal(t, "completed", store.job("doc").state)
		require.Equal(t, 2, store.job("doc").tries)
		sent := len(server.asked())
		require.Greater(t, sent, 10, "a part of the 90 was not kept")
		require.Less(t, sent, 30)
	})
}
