package retriever

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/stretchr/testify/require"
)

const (
	rerankTestKey      = "synthetic-rerank-key"
	rerankTestQuestion = "When does the archive open?"
)

func rerankChunks(n int) []domain.ScoredChunk {
	chunks := make([]domain.ScoredChunk, n)
	for i := range chunks {
		chunks[i] = domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(fmt.Sprint(i)), Text: fmt.Sprintf("Archive passage %d", i)}, Score: .9}
	}
	return chunks
}

func rerankedIDs(chunks []domain.ScoredChunk) []string {
	ids := make([]string, len(chunks))
	for i, chunk := range chunks {
		ids[i] = string(chunk.Chunk.ID)
	}
	return ids
}

func httpReranker(t *testing.T, base, key string) *HTTPReranker {
	t.Helper()
	r, err := NewHTTPReranker(&config.Config{RerankBaseURL: base, RerankModel: "rerank-model", RerankAPIKey: key, OpenAIAPIKey: "chat-key"})
	require.NoError(t, err)
	return r
}

// rerankServer answers every request with one status and body.
func rerankServer(t *testing.T, status int, body string) (server *httptest.Server, calls *atomic.Int32) {
	t.Helper()
	calls = &atomic.Int32{}
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, calls
}

func TestHTTPRerankRequestAndOrdering(t *testing.T) {
	for _, tc := range []struct{ name, key, authorization string }{
		{"with key", rerankTestKey, "Bearer " + rerankTestKey},
		{"without key", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type received struct {
				method, path, authorization, contentType string
				body                                     []byte
			}
			requests := make(chan received, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests <- received{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), body}
				_, _ = io.WriteString(w, `{"id":"r","model":"other","usage":{"total_tokens":9},"results":[
					{"index":0,"relevance_score":-4.25,"document":{"text":"ignored"}},
					{"index":2,"relevance_score":7.5},
					{"index":1,"relevance_score":7.5}]}`)
			}))
			t.Cleanup(server.Close)
			chunks := rerankChunks(3)
			got, err := httpReranker(t, server.URL+"/v1/", tc.key).Rerank(t.Context(), rerankTestQuestion, chunks)
			require.NoError(t, err)
			require.Len(t, requests, 1)
			request := <-requests
			require.Equal(t, http.MethodPost, request.method)
			require.Equal(t, "/v1/rerank", request.path)
			require.Equal(t, tc.authorization, request.authorization)
			require.Equal(t, "application/json", request.contentType)
			require.JSONEq(t, `{"model":"rerank-model","query":"When does the archive open?","documents":["Archive passage 0","Archive passage 1","Archive passage 2"]}`, string(request.body))

			require.Equal(t, []string{"1", "2", "0"}, rerankedIDs(got))
			require.Equal(t, 7.5, *got[0].RerankScore)
			require.Equal(t, -4.25, *got[2].RerankScore)
			require.Equal(t, .9, got[0].Score)
			require.Equal(t, rerankChunks(3), chunks)
		})
	}
}

func TestHTTPRerankCandidateBounds(t *testing.T) {
	for _, n := range []int{1, 100, 101} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			sent := make(chan int, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Documents []string `json:"documents"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				sent <- len(request.Documents)
				type result struct {
					Index int     `json:"index"`
					Score float64 `json:"relevance_score"`
				}
				results := make([]result, len(request.Documents))
				for i := range results {
					results[i] = result{i, float64(i)}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
			}))
			t.Cleanup(server.Close)
			got, err := httpReranker(t, server.URL, "").Rerank(t.Context(), rerankTestQuestion, rerankChunks(n))
			require.NoError(t, err)
			scored := min(n, 100)
			require.Equal(t, scored, <-sent)
			require.Len(t, got, n)
			require.Equal(t, fmt.Sprint(scored-1), string(got[0].Chunk.ID))
			require.Equal(t, "0", string(got[scored-1].Chunk.ID))
			if n > 100 {
				require.Equal(t, "100", string(got[100].Chunk.ID))
				require.Nil(t, got[100].RerankScore)
			}
		})
	}
}

func TestHTTPRerankEmptySkipsCall(t *testing.T) {
	server, calls := rerankServer(t, http.StatusOK, `{"results":[]}`)
	got, err := httpReranker(t, server.URL, "").Rerank(t.Context(), rerankTestQuestion, nil)
	require.NoError(t, err)
	require.Empty(t, got)
	require.Zero(t, calls.Load())
}

func TestHTTPRerankRejectsInvalidResponses(t *testing.T) {
	const canary = "response-canary"
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"no results", 200, `{}`},
		{"short list", 200, `{"results":[{"index":0,"relevance_score":1}]}`},
		{"extra result", 200, `{"results":[{"index":0,"relevance_score":1},{"index":1,"relevance_score":1},{"index":2,"relevance_score":1}]}`},
		{"duplicate", 200, `{"results":[{"index":0,"relevance_score":1},{"index":0,"relevance_score":2}]}`},
		{"negative index", 200, `{"results":[{"index":-1,"relevance_score":1},{"index":0,"relevance_score":2}]}`},
		{"large index", 200, `{"results":[{"index":2,"relevance_score":1},{"index":0,"relevance_score":2}]}`},
		{"fractional index", 200, `{"results":[{"index":0.5,"relevance_score":1},{"index":1,"relevance_score":2}]}`},
		{"missing index", 200, `{"results":[{"relevance_score":1},{"index":1,"relevance_score":2}]}`},
		{"missing score", 200, `{"results":[{"index":0},{"index":1,"relevance_score":2}]}`},
		{"null score", 200, `{"results":[{"index":0,"relevance_score":null},{"index":1,"relevance_score":2}]}`},
		{"nan score", 200, `{"results":[{"index":0,"relevance_score":NaN},{"index":1,"relevance_score":2}]}`},
		{"infinite score", 200, `{"results":[{"index":0,"relevance_score":1e999},{"index":1,"relevance_score":2}]}`},
		{"bare array", 200, `[{"index":0,"score":1},{"index":1,"score":2}]`},
		{"not JSON", 200, canary},
		{"oversize", 200, `{"results":[{"index":0,"relevance_score":1},{"index":1,"relevance_score":2}],"padding":"` + strings.Repeat("x", 4<<20) + `"}`},
		{"400", 400, canary},
		{"401", 401, canary},
		{"429", 429, canary},
		{"500", 500, canary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, calls := rerankServer(t, tc.status, tc.body)
			chunks := rerankChunks(2)
			got, err := httpReranker(t, server.URL, rerankTestKey).Rerank(t.Context(), rerankTestQuestion, chunks)
			require.Error(t, err)
			require.Nil(t, got)
			require.Equal(t, rerankChunks(2), chunks)
			require.EqualValues(t, 1, calls.Load(), "a failed request must not be retried")
			for _, private := range []string{canary, rerankTestKey, rerankTestQuestion, "Archive passage", server.URL, server.Listener.Addr().String()} {
				require.NotContains(t, err.Error(), private)
			}
			var status *llm.RerankStatusError
			require.Equal(t, tc.status != 200, errors.As(err, &status))
			if status != nil {
				require.Equal(t, tc.status, status.Status)
			}
		})
	}
}

func TestHTTPRerankRefusesRedirects(t *testing.T) {
	target, targetCalls := rerankServer(t, http.StatusOK, `{"results":[{"index":0,"relevance_score":1}]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/rerank", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	_, err := httpReranker(t, server.URL, rerankTestKey).Rerank(t.Context(), rerankTestQuestion, rerankChunks(1))
	var status *llm.RerankStatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, http.StatusTemporaryRedirect, status.Status)
	require.NotContains(t, err.Error(), target.URL)
	require.Zero(t, targetCalls.Load())
}

func TestHTTPRerankUnreachableServerHidesAddress(t *testing.T) {
	server, _ := rerankServer(t, http.StatusOK, "")
	base := server.URL
	address := server.Listener.Addr().String()
	r := httpReranker(t, base, rerankTestKey)
	server.Close()
	_, err := r.Rerank(t.Context(), rerankTestQuestion, rerankChunks(1))
	require.Error(t, err)
	require.NotContains(t, err.Error(), address)
	require.NotContains(t, err.Error(), rerankTestKey)
}

func TestHTTPRerankHonorsContext(t *testing.T) {
	for _, mode := range []string{"timeout", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			arrived := make(chan struct{})
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				close(arrived)
				<-release
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			ctx, cancel := context.WithCancel(t.Context())
			want := context.Canceled
			if mode == "timeout" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
				want = context.DeadlineExceeded
			} else {
				go func() {
					<-arrived
					cancel()
				}()
			}
			defer cancel()
			_, err := httpReranker(t, server.URL, "").Rerank(ctx, rerankTestQuestion, rerankChunks(1))
			require.ErrorIs(t, err, want)
		})
	}
}

func TestHTTPRerankChecksEvidenceBeforeSend(t *testing.T) {
	server, calls := rerankServer(t, http.StatusOK, `{"results":[{"index":0,"relevance_score":1}]}`)
	r := httpReranker(t, server.URL, "")
	revoked := errors.New("evidence revoked")
	checks := 0
	ctx := domain.WithEvidenceCheck(t.Context(), func(context.Context) error {
		checks++
		return revoked
	})
	_, err := r.Rerank(ctx, rerankTestQuestion, rerankChunks(1))
	require.ErrorIs(t, err, domain.ErrEvidenceCheck)
	require.ErrorIs(t, err, revoked)
	require.Equal(t, 1, checks)
	require.Zero(t, calls.Load())

	ctx = domain.WithEvidenceCheck(t.Context(), func(context.Context) error {
		checks++
		return nil
	})
	_, err = r.Rerank(ctx, rerankTestQuestion, rerankChunks(1))
	require.NoError(t, err)
	require.Equal(t, 2, checks)
	require.EqualValues(t, 1, calls.Load())
}

func TestNewHTTPRerankerRejectsInvalidSettings(t *testing.T) {
	server, _ := rerankServer(t, http.StatusOK, "")
	for _, cfg := range []*config.Config{
		{RerankBaseURL: "", RerankModel: "m"},
		{RerankBaseURL: "file:/private", RerankModel: "m"},
		{RerankBaseURL: server.URL, RerankModel: "m", RerankAPIKey: "private key"},
	} {
		_, err := NewHTTPReranker(cfg)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private")
	}
}

// The scores alternate between two values over 100 candidates, because an unstable
// sort also keeps the order of short or already sorted lists.
func TestRerankRankingKeepsRetrievalOrderOnTies(t *testing.T) {
	chunks := rerankChunks(100)
	ranking := newRerankRanking(chunks, len(chunks))
	var want []string
	for _, parity := range []int{1, 0} {
		for i := range chunks {
			if i%2 == parity {
				want = append(want, string(chunks[i].Chunk.ID))
			}
		}
	}
	for i := range chunks {
		score := float64(i % 2)
		require.NoError(t, addRerankResult(ranking, &i, &score))
	}
	got, err := ranking.sorted()
	require.NoError(t, err)
	require.Equal(t, want, rerankedIDs(got))
}

func TestRerankRankingRejectsNonFiniteScores(t *testing.T) {
	for _, score := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		index := 0
		require.Error(t, addRerankResult(newRerankRanking(rerankChunks(1), 1), &index, &score))
	}
}
