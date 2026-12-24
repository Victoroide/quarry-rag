package embedder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const throttlingMessage = "Too many requests, please wait before trying again."

// answer is one response of the fake provider.
type answer struct {
	status     int
	code       string
	body       string
	retryAfter string
}

var (
	embedded  = answer{status: http.StatusOK, body: `{"embedding":[1,0]}`}
	throttled = answer{status: http.StatusTooManyRequests, code: "ThrottlingException", body: fmt.Sprintf(`{"message":%q}`, throttlingMessage)}
)

// provider answers in memory, so that the SDK runs on virtual time.
type provider func(context.Context) (answer, error)

func (p provider) Do(r *http.Request) (*http.Response, error) {
	a, err := p(r.Context())
	if err != nil {
		return nil, err
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if a.code != "" {
		header.Set("X-Amzn-Errortype", a.code)
	}
	if a.retryAfter != "" {
		header.Set("X-Amz-Retry-After", a.retryAfter)
	}
	return &http.Response{StatusCode: a.status, Header: header, Body: io.NopCloser(strings.NewReader(a.body)), Request: r}, nil
}

// delayed is p with a time that each answer takes.
func delayed(latency time.Duration, p provider) provider {
	return func(ctx context.Context) (answer, error) {
		select {
		case <-ctx.Done():
			return answer{}, ctx.Err()
		case <-time.After(latency):
		}
		return p(ctx)
	}
}

func always(a answer) provider { return func(context.Context) (answer, error) { return a, nil } }

// limitTestEmbedder is the embedder of the service with its retry settings and
// default timeout, and with p in place of the network.
func limitTestEmbedder(t *testing.T, attempts int, p provider) *BedrockEmbedder {
	t.Helper()
	e, err := NewBedrockEmbedder(t.Context(), &config.Config{
		AWSRegion: "us-east-1", AWSAccessKeyID: "test-key", AWSSecretKey: "test-secret", AWSMaxAttempts: attempts,
		BedrockEmbedModel: "amazon.titan-embed-text-v2:0", EmbeddingDimensions: 2, EmbedConcurrency: 10, EmbedTimeout: 15 * time.Second,
	})
	require.NoError(t, err)
	e.rt = bedrockruntime.New(e.rt.Options(), func(o *bedrockruntime.Options) { o.HTTPClient = p })
	return e
}

// minuteLimit accepts perMinute requests in each minute, in a window that starts
// with a request, or from a bucket that holds ten seconds of them and refills.
type minuteLimit struct {
	mu        sync.Mutex
	perMinute int
	refill    bool
	tokens    float64
	since     time.Time
	accepted  int
}

func (l *minuteLimit) allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	size, elapsed := float64(l.perMinute), now.Sub(l.since)
	switch {
	case l.refill:
		size /= 6
		l.tokens = min(size, l.tokens+elapsed.Minutes()*float64(l.perMinute))
		l.since = now
	case elapsed >= time.Minute:
		l.tokens, l.since = size, now
	}
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	l.accepted++
	return true
}

func (l *minuteLimit) serve(context.Context) (answer, error) {
	if l.allow() {
		return embedded, nil
	}
	return throttled, nil
}

type queuedJob struct {
	domain.Job
	next   time.Time
	state  string
	reason string
}

// memoryJobs is a job queue with the claim and retry rules of the stored one.
type memoryJobs struct {
	mu   sync.Mutex
	jobs []*queuedJob
	open int
	done chan struct{}
}

func newMemoryJobs(documents, chunks int) *memoryJobs {
	q := &memoryJobs{open: documents, done: make(chan struct{})}
	for i := range documents {
		q.jobs = append(q.jobs, &queuedJob{state: "pending", next: time.Now(), Job: domain.Job{
			Document:    domain.Document{ID: domain.DocumentID(fmt.Sprint("doc-", i)), Content: fmt.Sprint(chunks)},
			Incarnation: uuid.NewString(),
		}})
	}
	return q
}

func (q *memoryJobs) ClaimJob(_ context.Context, owner string, _ time.Duration, _ int) (*domain.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.state == "pending" && !j.next.After(time.Now()) {
			j.state, j.LeaseOwner, j.LeaseToken = "running", owner, uuid.NewString()
			j.Attempts++
			claimed := j.Job
			return &claimed, nil
		}
	}
	return nil, nil
}

func (q *memoryJobs) HeartbeatJob(context.Context, domain.Job, time.Duration) (bool, error) {
	return true, nil
}
func (*memoryJobs) PostponeJob(context.Context, domain.Job, time.Duration, string) error { return nil }

func (q *memoryJobs) set(id domain.DocumentID, state, reason string, next time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.Document.ID == id {
			j.state, j.reason, j.next = state, reason, next
		}
	}
	if state == "pending" {
		return
	}
	q.open--
	if q.open == 0 {
		close(q.done)
	}
}

func (q *memoryJobs) CompleteJob(_ context.Context, job domain.Job, _ []domain.Chunk, _ domain.IndexObservation) (bool, error) {
	q.set(job.Document.ID, "completed", "", time.Time{})
	return true, nil
}

func (q *memoryJobs) RetryJob(_ context.Context, job domain.Job, delay time.Duration, reason string) error {
	q.set(job.Document.ID, "pending", reason, time.Now().Add(delay))
	return nil
}

func (q *memoryJobs) FailJob(_ context.Context, job domain.Job, reason string) error {
	q.set(job.Document.ID, "failed", reason, time.Time{})
	return nil
}

func (q *memoryJobs) ReleaseJob(context.Context, domain.Job) error { return nil }

func (q *memoryJobs) count(state string) (n int) {
	for _, j := range q.jobs {
		if j.state == state {
			n++
		}
	}
	return n
}

// countedChunks makes as many chunks as the text of the document says.
type countedChunks struct{}

func (countedChunks) ID() pipeline.StageID { return pipeline.StageChunk }

func (countedChunks) Run(_ context.Context, ic *pipeline.IngestContext) error {
	var n int
	if _, err := fmt.Sscan(ic.RawText, &n); err != nil {
		return err
	}
	for i := range n {
		ic.Chunks = append(ic.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprint(ic.DocumentID, "-", i)), Index: i, Text: "text"})
	}
	return nil
}

// ingest runs the worker with its default settings until every document has ended.
func ingest(t *testing.T, e *BedrockEmbedder, documents, chunks int) *memoryJobs {
	t.Helper()
	testutil.SetDefaultLogger(t, slog.New(slog.DiscardHandler))
	jobs := newMemoryJobs(documents, chunks)
	w := worker.New(jobs, []pipeline.Stage{countedChunks{}, pipeline.NewEmbedStage(e, 10)}, nil, worker.Options{
		Owner: "worker", Workers: 2, MaxAttempts: 5, Lease: 2 * time.Minute, PollInterval: time.Second, JobTimeout: 15 * time.Minute,
	})
	w.Start(t.Context())
	select {
	case <-jobs.done:
	case <-time.After(24 * time.Hour):
		t.Error("documents are still open after a day")
	}
	w.Shutdown()
	return jobs
}

func TestBedrockIngestionWaitsForTheMinuteLimit(t *testing.T) {
	const documents, chunks, perMinute = 20, 550, 600
	for _, refill := range []bool{false, true} {
		for _, attempts := range []int{1, 4, 10} {
			t.Run(fmt.Sprintf("refill=%t/attempts=%d", refill, attempts), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					limit := &minuteLimit{perMinute: perMinute, refill: refill}
					start := time.Now()
					jobs := ingest(t, limitTestEmbedder(t, attempts, delayed(100*time.Millisecond, limit.serve)), documents, chunks)
					t.Logf("completed=%d failed=%d embedded=%d of %d in %s", jobs.count("completed"), jobs.count("failed"), limit.accepted, documents*chunks, time.Since(start).Round(time.Second))
					for _, j := range jobs.jobs {
						require.Equal(t, "completed", j.state, "%s: %s", j.Document.ID, j.reason)
						require.Equal(t, 1, j.Attempts, "%s", j.Document.ID)
					}
					require.Equal(t, documents*chunks, limit.accepted, "each chunk is embedded once")
				})
			})
		}
	}
}

func TestBedrockIngestionKeepsTheProviderReason(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   answer
		attempts int
		reason   string
	}{
		{"throttled for good", throttled, 5,
			"exceeded maximum number of attempts, 4, https response error StatusCode: 429, RequestID: , ThrottlingException: " + throttlingMessage},
		{"refused", answer{status: http.StatusBadRequest, code: "ValidationException", body: `{"message":"malformed input"}`}, 1,
			"https response error StatusCode: 400, RequestID: , ValidationException: malformed input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				jobs := ingest(t, limitTestEmbedder(t, 4, always(tc.answer)), 1, 1)
				job := jobs.jobs[0]
				require.Equal(t, "failed", job.state)
				require.Equal(t, tc.attempts, job.Attempts)
				require.Equal(t, "pipeline: stage embed failed: embed_stage: chunk doc-0-0: embedder: invoke model: operation error Bedrock Runtime: InvokeModel, "+tc.reason, job.reason)
			})
		})
	}
}

func TestBedrockRetriesEndBeforeTheDeadline(t *testing.T) {
	throttledWith := func(retryAfter string) answer {
		a := throttled
		a.retryAfter = retryAfter
		return a
	}
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		answer    answer
		throttled bool
	}{
		{"throttled", 15 * time.Second, throttled, true},
		{"the server asks for a longer wait", 5 * time.Second, throttledWith("4500"), true},
		{"unreadable wait", 15 * time.Second, throttledWith("soon"), true},
		{"internal error", 15 * time.Second, answer{status: http.StatusInternalServerError, code: "InternalServerException", body: `{"message":"failed"}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The backoff is random, so one run does not show that every wait is checked.
			for range 50 {
				synctest.Test(t, func(t *testing.T) {
					e := limitTestEmbedder(t, 10, always(tc.answer))
					e.timeout = tc.timeout
					start := time.Now()
					_, err := e.Embed(t.Context(), "text")
					require.Error(t, err)
					require.NotErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, tc.throttled, errors.Is(err, domain.ErrUpstreamThrottled), "%v", err)
					require.Equal(t, !tc.throttled, errors.Is(err, domain.ErrModelFailed), "%v", err)
					require.Less(t, time.Since(start), tc.timeout-time.Second)
				})
			}
		})
	}
}

// One failure that passes must not cost a call, however short its time limit is.
func TestBedrockRetriesAShortFailure(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 30 * time.Second} {
		for _, latency := range []time.Duration{0, 100 * time.Millisecond, 300 * time.Millisecond} {
			for _, failure := range []answer{throttled, {status: http.StatusInternalServerError, code: "InternalServerException", body: "{}"}} {
				t.Run(fmt.Sprintf("timeout=%s/latency=%s/%d", timeout, latency, failure.status), func(t *testing.T) {
					for range 30 {
						synctest.Test(t, func(t *testing.T) {
							requests := 0
							e := limitTestEmbedder(t, 4, delayed(latency, func(context.Context) (answer, error) {
								requests++
								if requests == 1 {
									return failure, nil
								}
								return embedded, nil
							}))
							e.timeout = timeout
							_, err := e.Embed(t.Context(), "text")
							require.NoError(t, err)
							require.Equal(t, 2, requests)
						})
					}
				})
			}
		}
	}
}

// The margin is bounded, so a slow failure leaves a long call its retry.
func TestBedrockRetriesASlowFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		e := limitTestEmbedder(t, 4, delayed(12*time.Second, func(context.Context) (answer, error) {
			requests++
			if requests == 1 {
				return answer{status: http.StatusRequestTimeout, code: "ModelTimeoutException", body: "{}"}, nil
			}
			return embedded, nil
		}))
		e.timeout = 30 * time.Second
		_, err := e.Embed(t.Context(), "text")
		require.NoError(t, err)
		require.Equal(t, 2, requests)
	})
}

// A retry that ran into the deadline would hide the limit from ingestion.
func TestBedrockShortTimeLimitReportsTheLimit(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 2 * time.Second} {
		for _, latency := range []time.Duration{0, 100 * time.Millisecond, 300 * time.Millisecond, 450 * time.Millisecond} {
			t.Run(fmt.Sprintf("timeout=%s/latency=%s", timeout, latency), func(t *testing.T) {
				for range 50 {
					synctest.Test(t, func(t *testing.T) {
						e := limitTestEmbedder(t, 4, delayed(latency, always(throttled)))
						e.timeout = timeout
						_, err := e.Embed(t.Context(), "text")
						require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
					})
				}
			})
		}
	}
}

func TestBedrockRetriesAShortLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		e := limitTestEmbedder(t, 4, func(context.Context) (answer, error) {
			requests++
			if requests < 4 {
				return throttled, nil
			}
			return embedded, nil
		})
		vector, err := e.Embed(t.Context(), "text")
		require.NoError(t, err)
		require.Equal(t, []float32{1, 0}, vector)
		require.Equal(t, 4, requests)
	})
}
