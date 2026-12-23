package handler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
)

var queryOutcomeSample = regexp.MustCompile(`(?m)^quarry_queries_total\{outcome="([^"]*)"\} (\S+)$`)

// queryOutcomes returns the counted outcomes, as they are in a scrape.
func queryOutcomes(t *testing.T, service *metrics.Service) map[string]string {
	t.Helper()
	var text strings.Builder
	require.NoError(t, service.Registry.WriteText(&text))
	outcomes := map[string]string{}
	for _, match := range queryOutcomeSample.FindAllStringSubmatch(text.String(), -1) {
		outcomes[match[1]] = match[2]
	}
	return outcomes
}

type outcomeConverser struct {
	queryStreamConverser
	answer func(context.Context) (*bedrockruntime.ConverseOutput, error)
}

func (c *outcomeConverser) ConverseWithModelAndSystem(ctx context.Context, _, _ string, _ []brtypes.Message, _ float32, _ int) (*bedrockruntime.ConverseOutput, error) {
	return c.answer(ctx)
}

func TestEachQueryCountsOneOutcome(t *testing.T) {
	const query = `{"query":"archive","mode":"global"}`
	failed := domain.ModelFailed(errors.New("synthetic failure"))
	busy := domain.UpstreamThrottled(0)
	changed := fmt.Errorf("%w: %w", domain.ErrEvidenceCheck, pipeline.ErrEvidenceScopeChanged)
	wait := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	tests := []struct {
		name, body, token string
		stream            bool
		timeout           time.Duration
		// call answers the model request; fn is nil for a complete answer.
		call func(ctx context.Context, fn func(string) error) error
		// leave ends the request once the model is called, or after the first event of a stream.
		leave  bool
		status int
		want   string
	}{
		{name: "complete answer", status: 200, want: "completed"},
		{name: "streamed answer", stream: true, status: 200, want: "completed"},
		{name: "invalid body", body: `{"query":`, status: 400, want: "refused"},
		{name: "invalid value", body: `{"query":""}`, status: 400, want: "refused"},
		{name: "invalid body of a stream", body: `{"query":`, stream: true, status: 400, want: "refused"},
		{name: "wrong token", token: "other", status: 401, want: "refused"},
		{name: "model fails", status: 502, want: "model_failed", call: func(context.Context, func(string) error) error { return failed }},
		{name: "model is busy", status: 503, want: "upstream_throttled", call: func(context.Context, func(string) error) error { return busy }},
		{name: "documents change", status: 503, want: "evidence_changed", call: func(context.Context, func(string) error) error { return changed }},
		{name: "documents change during a stream", stream: true, status: 200, want: "evidence_changed", call: func(_ context.Context, fn func(string) error) error {
			return errors.Join(fn("Archive "), changed)
		}},
		{name: "stream fails after an event", stream: true, status: 200, want: "model_failed", call: func(_ context.Context, fn func(string) error) error {
			return errors.Join(fn("Archive "), failed)
		}},
		{name: "time limit", timeout: 100 * time.Millisecond, status: 504, want: "timeout", call: func(ctx context.Context, _ func(string) error) error { return wait(ctx) }},
		{name: "time limit of a stream", stream: true, timeout: 100 * time.Millisecond, status: 200, want: "timeout", call: func(ctx context.Context, _ func(string) error) error { return wait(ctx) }},
		{name: "caller leaves", leave: true, want: "canceled", call: func(ctx context.Context, _ func(string) error) error { return wait(ctx) }},
		{name: "caller leaves a stream", stream: true, leave: true, status: 200, want: "canceled", call: func(ctx context.Context, _ func(string) error) error { return wait(ctx) }},
		{name: "caller leaves and the model reports a failure", leave: true, want: "canceled", call: func(ctx context.Context, _ func(string) error) error {
			_ = wait(ctx)
			return failed
		}},
		{name: "panic", status: 500, want: "internal", call: func(context.Context, func(string) error) error { panic("synthetic") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := make(chan struct{}, 1)
			run := func(ctx context.Context, fn func(string) error) (*bedrockruntime.ConverseOutput, error) {
				called <- struct{}{}
				if tt.call != nil {
					if err := tt.call(ctx, fn); err != nil {
						return nil, err
					}
				} else if fn != nil {
					if err := fn("Archive evidence"); err != nil {
						return nil, err
					}
				}
				return deadlineOutput("Archive evidence", brtypes.StopReasonEndTurn), nil
			}
			c := &outcomeConverser{answer: func(ctx context.Context) (*bedrockruntime.ConverseOutput, error) { return run(ctx, nil) }}
			c.call = run
			cfg := streamQueryConfig()
			if tt.timeout > 0 {
				cfg.QueryTimeout = tt.timeout
			}
			service := metrics.NewService(nil)
			mux := http.NewServeMux()
			mux.HandleFunc("POST /query", middleware.RequireServiceTokens([]string{"synthetic-token"}, streamQueryHandler(cfg, true, c)))
			mux.HandleFunc("POST /ingest", func(w http.ResponseWriter, r *http.Request) {
				writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "synthetic")
			})
			h := middleware.Metrics(middleware.Recovery(mux), service)
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				h.ServeHTTP(w, r)
			}))
			defer srv.Close()
			// Another route never counts as a query.
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", http.NoBody))

			ctx, cancel := context.WithCancel(testBudget(t))
			defer cancel()
			body, serviceToken := query, "synthetic-token"
			if tt.body != "" {
				body = tt.body
			}
			if tt.token != "" {
				serviceToken = tt.token
			}
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/query", strings.NewReader(body))
			require.NoError(t, err)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Service-Token", serviceToken)
			if tt.stream {
				r.Header.Set("Accept", "text/event-stream")
			}
			if tt.leave && !tt.stream {
				go func() { <-called; cancel() }()
			}
			resp, err := http.DefaultClient.Do(r)
			if tt.leave && !tt.stream {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				require.Equal(t, tt.status, resp.StatusCode)
				if tt.leave {
					_, err = bufio.NewReader(resp.Body).ReadString('\n')
					require.NoError(t, err)
					cancel()
				}
				_, _ = io.Copy(io.Discard, resp.Body)
			}
			<-done
			require.Equal(t, map[string]string{tt.want: "1"}, queryOutcomes(t, service))
		})
	}
}

func TestQueryRefusedByAFullQueueCountsOnce(t *testing.T) {
	cfg := streamQueryConfig()
	cfg.QueryConcurrency = 1
	entered, release := make(chan struct{}), make(chan struct{})
	c := &outcomeConverser{answer: func(context.Context) (*bedrockruntime.ConverseOutput, error) {
		close(entered)
		<-release
		return deadlineOutput("Archive evidence", brtypes.StopReasonEndTurn), nil
	}}
	service := metrics.NewService(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /query", streamQueryHandler(cfg, true, c))
	h := middleware.Metrics(mux, service)
	send := func() int {
		r := streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`)
		r.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	first := make(chan int, 1)
	go func() { first <- send() }()
	<-entered
	require.Equal(t, http.StatusServiceUnavailable, send())
	close(release)
	require.Equal(t, http.StatusOK, <-first)
	require.Equal(t, map[string]string{"overloaded": "1", "completed": "1"}, queryOutcomes(t, service))
}

// brokenWriter fails like a connection that the caller closed.
type brokenWriter struct{ *httptest.ResponseRecorder }

func (w brokenWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("write: %w", io.ErrClosedPipe) }

func TestQueryWithALostConnectionCountsAsCanceled(t *testing.T) {
	for _, accept := range []string{"application/json", "text/event-stream"} {
		t.Run(accept, func(t *testing.T) {
			c := &outcomeConverser{answer: func(context.Context) (*bedrockruntime.ConverseOutput, error) {
				return deadlineOutput("Archive evidence", brtypes.StopReasonEndTurn), nil
			}}
			c.call = func(_ context.Context, fn func(string) error) (*bedrockruntime.ConverseOutput, error) {
				return nil, fn("Archive")
			}
			service := metrics.NewService(nil)
			mux := http.NewServeMux()
			mux.HandleFunc("POST /query", streamQueryHandler(streamQueryConfig(), true, c))
			r := streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`)
			r.Header.Set("Accept", accept)
			middleware.Metrics(mux, service).ServeHTTP(brokenWriter{httptest.NewRecorder()}, r)
			require.Equal(t, map[string]string{"canceled": "1"}, queryOutcomes(t, service))
		})
	}
}

// Every error code of a failed query is an outcome of the metric, and the metric
// has no code that a query cannot return.
func TestQueryOutcomesMatchTheErrorCodes(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "errors.go", nil, 0)
	require.NoError(t, err)
	// The recovery middleware answers a panic with internal.
	want := map[string]bool{metrics.QueryCompleted: true, metrics.QueryRefused: true, metrics.QueryCanceled: true, "internal": true}
	ast.Inspect(file.Scope.Lookup("queryErrorResponse").Decl.(*ast.FuncDecl), func(n ast.Node) bool {
		if field, ok := n.(*ast.KeyValueExpr); ok && field.Key.(*ast.Ident).Name == "Error" {
			code, unquoteErr := strconv.Unquote(field.Value.(*ast.BasicLit).Value)
			require.NoError(t, unquoteErr)
			want[code] = true
		}
		return true
	})
	require.Greater(t, len(want), 10)
	require.ElementsMatch(t, slices.Collect(maps.Keys(want)), metrics.QueryOutcomes())
}

// One query makes one embedding and one answer, and the counters show both.
func TestAQueryCountsItsModelCallsAndTokens(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/embeddings":
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`)
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"content":"Archive evidence"},"finish_reason":"stop"}],"usage":{"prompt_tokens":40,"completion_tokens":5}}`)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
	}))
	defer provider.Close()
	cfg := streamQueryConfig()
	cfg.LLMProvider, cfg.OpenAIBaseURL, cfg.OpenAIChatModel, cfg.OpenAIEmbeddingModel = "openai", provider.URL+"/v1", "chat", "embed"
	cfg.EmbeddingDimensions, cfg.EmbedConcurrency, cfg.EmbedTimeout = 8, 1, time.Minute
	emb, err := embedder.NewOpenAIEmbedder(cfg)
	require.NoError(t, err)
	client, err := llm.NewOpenAIClient(cfg)
	require.NoError(t, err)
	amb := llm.NewAmbassador(cfg)
	amb.SetGenerator(client)
	chunks := []domain.ScoredChunk{{Chunk: domain.Chunk{ID: "chunk", DocumentID: "document", Text: "Archive evidence"}, Score: .9}}
	service := metrics.NewService(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /query", QueryHandler(retriever.NewRetriever(citationQueryStore{chunks: chunks}, emb, .7, 10), amb, cfg, nil))
	r := streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`)
	r.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	middleware.Metrics(mux, service).ServeHTTP(rec, r)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var text strings.Builder
	require.NoError(t, service.Registry.WriteText(&text))
	var samples []string
	for line := range strings.Lines(text.String()) {
		if strings.HasPrefix(line, "quarry_model_") {
			samples = append(samples, strings.TrimSpace(line))
		}
	}
	require.Equal(t, []string{
		`quarry_model_calls_total{purpose="answer",model="configured",result="completed"} 1`,
		`quarry_model_calls_total{purpose="embedding",model="configured",result="completed"} 1`,
		`quarry_model_tokens_total{purpose="answer",model="configured",direction="input"} 40`,
		`quarry_model_tokens_total{purpose="answer",model="configured",direction="output"} 5`,
		`quarry_model_tokens_total{purpose="embedding",model="configured",direction="input"} 2`,
	}, samples)
	require.Equal(t, map[string]string{"completed": "1"}, queryOutcomes(t, service))
}
