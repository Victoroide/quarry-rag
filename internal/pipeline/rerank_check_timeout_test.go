package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const checkedRerankTimeout = 5 * time.Second

// numberedCheck runs check with the number of the evidence read, starting at 1.
type numberedCheck struct {
	reads *atomic.Int32
	check func(ctx context.Context, read int32) error
}

func (v numberedCheck) VisibleEvidence(ctx context.Context, chunks []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	if err := v.check(ctx, v.reads.Add(1)); err != nil {
		return nil, err
	}
	return chunks, nil
}

func (v numberedCheck) VisibleEvidenceWithPreviews(ctx context.Context, chunks []domain.ScoredChunk, _ []string) ([]domain.ScoredChunk, map[string]string, error) {
	got, err := v.VisibleEvidence(ctx, chunks)
	return got, nil, err
}

func untilDone(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// checkedRerankers returns each reranker with a server that counts its requests.
func checkedRerankers(t *testing.T, handle http.HandlerFunc) (map[string]retriever.Reranker, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		// An idle connection would keep the fake clock from advancing.
		w.Header().Set("Connection", "close")
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_AGENT_RUNTIME", server.URL)
	overHTTP, err := retriever.NewHTTPReranker(&config.Config{RerankBaseURL: server.URL, RerankModel: "rerank-model"})
	require.NoError(t, err)
	bedrock, err := retriever.NewBedrockReranker(t.Context(), &config.Config{AWSRegion: "us-east-1", AWSAccessKeyID: "fixture",
		AWSSecretKey: "fixture", AWSMaxAttempts: 2, RerankModelARN: "fixture"})
	require.NoError(t, err)
	return map[string]retriever.Reranker{"HTTP": overHTTP, "Bedrock": bedrock}, &requests
}

type checkedRerank struct {
	err    error
	qc     *QueryContext
	reads  int32
	logs   string
	metric string
}

// runCheckedRerank runs the stage on two chunks in retrieval order.
func runCheckedRerank(ctx context.Context, t *testing.T, r retriever.Reranker, refill bool, check func(context.Context, int32) error) checkedRerank {
	t.Helper()
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
	var reads atomic.Int32
	qc := &QueryContext{OriginalQuery: "private question", HostedVisibilityRefill: refill,
		EvidenceVisibility: numberedCheck{reads: &reads, check: check}, RetrievedChunks: checkedChunks()}
	m := metrics.NewService(nil)
	err := NewRerankStage(r, checkedRerankTimeout).Run(metrics.WithService(ctx, m), qc)
	var output strings.Builder
	require.NoError(t, m.Registry.WriteText(&output))
	return checkedRerank{err: err, qc: qc, reads: reads.Load(), logs: logs.String(), metric: output.String()}
}

func checkedChunks() []domain.ScoredChunk {
	return []domain.ScoredChunk{refillHit("a", "doc", "private alpha", .95), refillHit("b", "doc", "private beta", .9)}
}

// Check 1 runs in the stage and check 2 directly before the first send.
func TestRerankTimeoutDuringEvidenceCheckKeepsRetrievalOrder(t *testing.T) {
	rerankers, requests := checkedRerankers(t, func(http.ResponseWriter, *http.Request) {})
	for name, r := range rerankers {
		for _, endsAt := range []int32{1, 2} {
			t.Run(name+" check "+string('0'+endsAt), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), checkedRerankTimeout+time.Nanosecond)
					defer cancel()
					got := runCheckedRerank(ctx, t, r, false, func(ctx context.Context, read int32) error {
						if read == endsAt {
							return untilDone(ctx)
						}
						return nil
					})
					require.NoError(t, got.err)
					require.NoError(t, ctx.Err(), "the query must still have time")
					require.Equal(t, endsAt, got.reads)
					require.Equal(t, checkedChunks(), got.qc.RetrievedChunks)
					require.Contains(t, got.metric, "quarry_rerank_total{result=\"fallback\",cause=\"timeout\"} 1\n")
					require.NotContains(t, got.metric, "result=\"reranked\"")
					require.Equal(t, 1, strings.Count(got.logs, "\n"))
					require.Contains(t, got.logs, `level=WARN msg="reranking failed; retaining vector order" reason=timeout`)
					require.NotContains(t, got.logs, "private")
				})
			})
		}
	}
	require.Zero(t, requests.Load(), "document text left the process")
}

// lateContext has a deadline but never reports that it ended.
type lateContext struct{ context.Context }

func (lateContext) Done() <-chan struct{} { return nil }
func (lateContext) Err() error            { return nil }

func TestRerankEvidenceCheckFailureEndsQuery(t *testing.T) {
	lookupErr := errors.New("visibility lookup failed")
	for _, tc := range []struct {
		name   string
		parent time.Duration
		late   bool
		refill bool
		check  func(ctx context.Context, cancelQuery context.CancelFunc) error
		want   error
	}{
		{name: "revoked evidence", want: ErrEvidenceScopeChanged,
			check: func(context.Context, context.CancelFunc) error { return ErrEvidenceScopeChanged }},
		{name: "revoked evidence after the timeout", want: ErrEvidenceScopeChanged,
			check: func(ctx context.Context, _ context.CancelFunc) error {
				<-ctx.Done()
				return ErrEvidenceScopeChanged
			}},
		{name: "document set not found", want: domain.ErrDocumentSetNotFound,
			check: func(context.Context, context.CancelFunc) error { return domain.ErrDocumentSetNotFound }},
		{name: "database error", want: lookupErr,
			check: func(context.Context, context.CancelFunc) error { return lookupErr }},
		{name: "database error after the timeout", want: lookupErr,
			check: func(ctx context.Context, _ context.CancelFunc) error {
				<-ctx.Done()
				return lookupErr
			}},
		{name: "deadline of the database alone", want: context.DeadlineExceeded,
			check: func(context.Context, context.CancelFunc) error { return context.DeadlineExceeded }},
		{name: "canceled query", want: context.Canceled,
			check: func(ctx context.Context, cancelQuery context.CancelFunc) error {
				cancelQuery()
				return untilDone(ctx)
			}},
		{name: "query canceled after the timeout", want: context.DeadlineExceeded,
			check: func(ctx context.Context, cancelQuery context.CancelFunc) error {
				err := untilDone(ctx)
				cancelQuery()
				return err
			}},
		{name: "earlier query deadline", parent: checkedRerankTimeout - time.Nanosecond, want: context.DeadlineExceeded,
			check: func(ctx context.Context, _ context.CancelFunc) error { return untilDone(ctx) }},
		{name: "query deadline at the same moment", parent: checkedRerankTimeout, want: context.DeadlineExceeded,
			check: func(ctx context.Context, _ context.CancelFunc) error { return untilDone(ctx) }},
		{name: "query deadline at the same moment, reported late", parent: checkedRerankTimeout, late: true, want: context.DeadlineExceeded,
			check: func(ctx context.Context, _ context.CancelFunc) error { return untilDone(ctx) }},
		{name: "hosted visibility refill", refill: true, want: context.DeadlineExceeded,
			check: func(ctx context.Context, _ context.CancelFunc) error { return untilDone(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rerankers, requests := checkedRerankers(t, func(http.ResponseWriter, *http.Request) {})
			for name, r := range rerankers {
				for _, failsAt := range []int32{1, 2} {
					t.Run(name+" check "+string('0'+failsAt), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							parent := time.Hour
							if tc.parent != 0 {
								parent = tc.parent
							}
							ctx, cancel := context.WithTimeout(t.Context(), parent)
							defer cancel()
							if tc.late {
								ctx = lateContext{ctx}
							}
							got := runCheckedRerank(ctx, t, r, tc.refill, func(ctx context.Context, read int32) error {
								if read == failsAt {
									return tc.check(ctx, cancel)
								}
								return nil
							})
							require.ErrorIs(t, got.err, tc.want)
							require.ErrorIs(t, got.err, domain.ErrEvidenceCheck)
							require.Equal(t, failsAt, got.reads)
							require.NotContains(t, got.metric, "quarry_rerank_total{result=")
							require.Empty(t, got.logs)
						})
					})
				}
			}
			require.Zero(t, requests.Load(), "document text left the process")
		})
	}
}

// A page or a retry follows a request that already carried document text.
func TestRerankTimeoutDuringEvidenceCheckAfterSendEndsQuery(t *testing.T) {
	rerankers, requests := checkedRerankers(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"index":0,"relevanceScore":0.9}],"nextToken":"next"}`)
	})
	synctest.Test(t, func(t *testing.T) {
		got := runCheckedRerank(t.Context(), t, rerankers["Bedrock"], false, func(ctx context.Context, read int32) error {
			if read == 3 {
				return untilDone(ctx)
			}
			return nil
		})
		require.ErrorIs(t, got.err, domain.ErrEvidenceCheck)
		require.ErrorIs(t, got.err, context.DeadlineExceeded)
		require.EqualValues(t, 3, got.reads)
		require.NotContains(t, got.metric, "quarry_rerank_total{result=")
	})
	require.EqualValues(t, 1, requests.Load())
}
