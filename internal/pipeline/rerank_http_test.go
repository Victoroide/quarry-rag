package pipeline

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

func httpRerankStage(t *testing.T, base string, timeout time.Duration) *RerankStage {
	t.Helper()
	r, err := retriever.NewHTTPReranker(&config.Config{RerankBaseURL: base, RerankModel: "rerank-model", RerankAPIKey: "private-key"})
	require.NoError(t, err)
	return NewRerankStage(r, timeout)
}

func TestHTTPRerankFallbackKeepsRetrievalOrder(t *testing.T) {
	const valid = `{"results":[{"index":0,"relevance_score":1},{"index":1,"relevance_score":2}]`
	for _, tc := range []struct {
		name, body string
		status     int
		log, cause string
		redact     bool
	}{
		{name: "400", status: 400, body: "private body", log: "http_status=400", cause: "status"},
		{name: "401", status: 401, body: "private body", log: "http_status=401", cause: "status"},
		{name: "429", status: 429, body: "private body", log: "http_status=429", cause: "status"},
		{name: "500", status: 500, body: "private body", log: "http_status=500", cause: "status"},
		{name: "redirect", status: 307, log: "http_status=307", cause: "status"},
		{name: "invalid JSON", status: 200, body: "private body", log: "reason=upstream", cause: "invalid_response"},
		{name: "short list", status: 200, body: `{"results":[{"index":1,"relevance_score":2}]}`, log: "reason=upstream", cause: "incomplete"},
		{name: "empty list", status: 200, body: `{"results":[]}`, log: "reason=upstream", cause: "incomplete"},
		{name: "error object in a 200 answer", status: 200, body: `{"error":{"message":"private body"}}`, log: "reason=upstream", cause: "incomplete"},
		{name: "index out of range", status: 200, body: `{"results":[{"index":0,"relevance_score":1},{"index":7,"relevance_score":2}]}`, log: "reason=upstream", cause: "invalid_response"},
		{name: "repeated index", status: 200, body: `{"results":[{"index":0,"relevance_score":1},{"index":0,"relevance_score":2}]}`, log: "reason=upstream", cause: "invalid_response"},
		{name: "missing score", status: 200, body: `{"results":[{"index":0},{"index":1,"relevance_score":2}]}`, log: "reason=upstream", cause: "invalid_response"},
		{name: "oversize", status: 200, body: valid + `,"padding":"` + strings.Repeat("x", 4<<20) + `"}`, log: "reason=upstream", cause: "invalid_response"},
		{name: "unreachable", log: "reason=upstream", cause: "network"},
		{name: "timeout", log: "reason=timeout", cause: "timeout"},
		{name: "redacted", status: 500, body: "private body", log: `error="operation failed"`, cause: "status", redact: true},
		{name: "redacted invalid JSON", status: 200, body: "private body", log: `error="operation failed"`, cause: "invalid_response", redact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.name == "timeout" {
					<-release
					return
				}
				if tc.name == "redirect" {
					w.Header().Set("Location", "/private")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			timeout := 10 * time.Second
			switch tc.name {
			case "timeout":
				timeout = 50 * time.Millisecond
			case "unreachable":
				server.Close()
			}
			var logs bytes.Buffer
			testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
			m := metrics.NewService(nil)
			ctx := tracing.WithRedactIdentifiers(metrics.WithService(t.Context(), m), tc.redact)
			in := []domain.ScoredChunk{sc("a", .9), sc("b", .8)}
			qc := &QueryContext{OriginalQuery: "private question", RetrievedChunks: in, TopScore: .9}
			require.NoError(t, httpRerankStage(t, server.URL, timeout).Run(ctx, qc))
			require.Equal(t, []domain.ScoredChunk{sc("a", .9), sc("b", .8)}, qc.RetrievedChunks)
			require.Contains(t, logs.String(), "WARN")
			require.Contains(t, logs.String(), tc.log)
			require.Regexp(t, `\scause=`+tc.cause+`(\s|$)`, logs.String())
			require.NotContains(t, logs.String(), "private")
			require.NotContains(t, logs.String(), server.Listener.Addr().String())
			if tc.redact {
				require.NotContains(t, logs.String(), "http_status")
			}
			var output strings.Builder
			require.NoError(t, m.Registry.WriteText(&output))
			require.Contains(t, output.String(), "quarry_rerank_total{result=\"fallback\",cause=\""+tc.cause+"\"} 1\n")
			require.NotContains(t, output.String(), "result=\"reranked\"")
		})
	}
}

func TestHTTPRerankSuccessLogsNothing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"index":0,"relevance_score":0},{"index":1,"relevance_score":2}]}`)
	}))
	t.Cleanup(server.Close)
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
	m := metrics.NewService(nil)
	qc := &QueryContext{OriginalQuery: "hours?", RetrievedChunks: []domain.ScoredChunk{sc("a", .9), sc("b", .8)}, TopScore: .9}
	require.NoError(t, httpRerankStage(t, server.URL, 10*time.Second).Run(metrics.WithService(t.Context(), m), qc))
	require.Equal(t, []string{"b", "a"}, docIDs(qc.RetrievedChunks))
	require.Zero(t, *qc.RetrievedChunks[1].RerankScore)
	require.Equal(t, .8, qc.RetrievedChunks[0].Score)
	require.Empty(t, logs.String())
	var output strings.Builder
	require.NoError(t, m.Registry.WriteText(&output))
	require.Contains(t, output.String(), "quarry_rerank_total{result=\"reranked\",cause=\"\"} 1\n")
}

func TestHTTPRerankStopsOnRevokedEvidence(t *testing.T) {
	// Check 1 runs in the stage and check 2 immediately before the send.
	for _, revokedAt := range []int32{1, 2} {
		var calls, checks atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		t.Cleanup(server.Close)
		visibility := currentChunks{check: func(hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
			if checks.Add(1) >= revokedAt {
				return nil, nil
			}
			return hits, nil
		}}
		m := metrics.NewService(nil)
		qc := &QueryContext{OriginalQuery: "hours?", HostedVisibilityRefill: true, EvidenceVisibility: visibility,
			RetrievedChunks: []domain.ScoredChunk{refillHit("a", "doc", "Alpha.", .95), refillHit("b", "doc", "Beta.", .9)}}
		err := httpRerankStage(t, server.URL, 10*time.Second).Run(metrics.WithService(t.Context(), m), qc)
		require.ErrorIs(t, err, ErrEvidenceScopeChanged)
		require.ErrorIs(t, err, domain.ErrEvidenceCheck)
		require.Equal(t, revokedAt, checks.Load())
		require.Zero(t, calls.Load(), "document text left the process")
		var output strings.Builder
		require.NoError(t, m.Registry.WriteText(&output))
		require.NotContains(t, output.String(), "quarry_rerank_total{result=")
	}
}

func TestHTTPRerankStopsOnCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		cancel()
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	qc := &QueryContext{OriginalQuery: "hours?", RetrievedChunks: []domain.ScoredChunk{sc("a", .9)}}
	require.ErrorIs(t, httpRerankStage(t, server.URL, 10*time.Second).Run(ctx, qc), context.Canceled)
}
