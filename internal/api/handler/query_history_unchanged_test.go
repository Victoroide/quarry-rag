package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// modelServer is an embedding and chat endpoint that records each request body.
type modelServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	chunks   []domain.ScoredChunk
	// chat answers a chat request, and nil means the fixed answer.
	chat func(w http.ResponseWriter, r *http.Request, body string) bool
}

func newModelServer(t *testing.T) *modelServer {
	t.Helper()
	s := &modelServer{chunks: archiveEvidence()}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		s.record(r.Method + " " + r.URL.Path + " " + string(body))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/embeddings" {
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0,0]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
			return
		}
		if s.chat != nil && s.chat(w, r, string(body)) {
			return
		}
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"Archive evidence [1]."}}]}`+"\n\n"+
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				`data: {"choices":[],"usage":{"prompt_tokens":70,"completion_tokens":7}}`+"\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, chatAnswer("Archive evidence [1].", "stop", 70, 7))
	}))
	t.Cleanup(s.Close)
	return s
}

func chatAnswer(text, reason string, input, output int) string {
	encoded, _ := json.Marshal(text)
	return fmt.Sprintf(`{"choices":[{"index":0,"message":{"content":%s},"finish_reason":%q}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, encoded, reason, input, output)
}

// taken returns the recorded requests and forgets them.
func (s *modelServer) taken() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	requests := s.requests
	s.requests = nil
	return requests
}

// record adds a line to the requests.
func (s *modelServer) record(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, line)
}

// recordingStore records the scope of each search among the requests.
type recordingStore struct {
	domain.VectorStore
	server *modelServer
}

func (s recordingStore) QueryFiltered(_ context.Context, vector []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	var tenant *string
	if filter.Authorized != nil {
		tenant = &filter.Authorized.TenantID
	}
	scope, err := json.Marshal(struct {
		DocType     string
		DocumentIDs []string
		Collection  string
		Metadata    []domain.MetadataCondition
		Authorized  *string
	}{filter.DocType, filter.DocumentIDs, filter.Collection, filter.Metadata, tenant})
	if err != nil {
		return nil, err
	}
	s.server.record(fmt.Sprintf("SEARCH %v %d %s", vector, topK, scope))
	return s.server.chunks, nil
}

func (s *modelServer) config() *config.Config {
	return &config.Config{
		MaxChunksPerQuery: 10, QueryTimeout: time.Minute, SynthesisTimeout: 30 * time.Second,
		LLMProvider: "openai", OpenAIBaseURL: s.URL, OpenAIAPIKey: "key", OpenAIChatModel: "chat-model",
		EmbeddingProvider: "openai", OpenAIEmbeddingModel: "embedding-model", EmbeddingDimensions: 3, EmbedConcurrency: 1, EmbedTimeout: 10 * time.Second,
	}
}

func (s *modelServer) handler(t *testing.T, cfg *config.Config, opts ...QueryOption) http.HandlerFunc {
	t.Helper()
	emb, err := embedder.NewOpenAIEmbedder(cfg)
	require.NoError(t, err)
	client, err := llm.NewOpenAIClient(cfg)
	require.NoError(t, err)
	amb := llm.NewAmbassador(cfg)
	amb.SetGenerator(client)
	return QueryHandler(retriever.NewRetriever(recordingStore{server: s}, emb, .7, 10), amb, cfg, nil, opts...)
}

func archiveEvidence() []domain.ScoredChunk {
	metadata := map[string]any{"collection": "a", "doc_type": "report"}
	return []domain.ScoredChunk{
		{Chunk: domain.Chunk{ID: "chunk", DocumentID: "11111111-1111-4111-8111-111111111111", Index: 4, Text: "Archive evidence", Metadata: metadata}, Score: .9},
		{Chunk: domain.Chunk{ID: "other", DocumentID: "22222222-2222-4222-8222-222222222222", Index: 1, Text: "Storage rooms are dry", Metadata: metadata}, Score: .8},
	}
}

var (
	recordedBoundary = regexp.MustCompile(`excerpt-[0-9a-f]{16}`)
	recordedTimings  = regexp.MustCompile(`"([a-z_]+)":\d+([,}])`)
	recordedTimes    = regexp.MustCompile(`"time":"[^"]*",|,"duration":\d+`)
)

// TestQueryWithoutEarlierTurnsIsUnchanged compares each request to a model, each log
// line and each response with those recorded before the service accepted earlier turns.
func TestQueryWithoutEarlierTurnsIsUnchanged(t *testing.T) {
	var record strings.Builder
	for _, tc := range []struct {
		name, body string
		stream     bool
		empty      bool
		tune       func(*config.Config)
	}{
		{name: "answer", body: `{"query":"And what does it cost?"%s}`},
		{name: "answer with citations", body: `{"query":"Compare the archive and the storage","include_citations":true,"collection":"a","filter_doc_type":"report","allowed_document_ids":["11111111-1111-4111-8111-111111111111","22222222-2222-4222-8222-222222222222"],"max_chunks":3%s}`},
		{name: "stream", body: `{"query":"And what does it cost?","include_citations":true%s}`, stream: true},
		{name: "evidence", body: `{"query":"And what does it cost?","answer_mode":"evidence"%s}`},
		{name: "evidence stream", body: `{"query":"And what does it cost?","answer_mode":"evidence"%s}`, stream: true},
		{name: "no evidence", body: `{"query":"And what does it cost?"%s}`, empty: true},
		{name: "empty scope", body: `{"query":"And what does it cost?","allowed_document_ids":[]%s}`},
		{name: "evidence routing", body: `{"query":"And what does it cost?"%s}`, tune: func(cfg *config.Config) { cfg.RoutingPolicy = config.RoutingPolicyEvidence }},
	} {
		run := func(field string) string {
			var logs bytes.Buffer
			testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
			server := newModelServer(t)
			cfg := server.config()
			if tc.tune != nil {
				tc.tune(cfg)
			}
			if tc.empty {
				server.chunks = nil
			}
			reranker := queryReranker(func(_ context.Context, question string, chunks []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
				server.record("RERANK " + question)
				return chunks, nil
			})
			req := streamQueryRequest(t.Context(), fmt.Sprintf(tc.body, field))
			if !tc.stream {
				req.Header.Set("Accept", "application/json")
			}
			rec := httptest.NewRecorder()
			server.handler(t, cfg, WithReranker(reranker))(rec, req)

			var out strings.Builder
			fmt.Fprintf(&out, "== %s\n", tc.name)
			for _, request := range server.taken() {
				fmt.Fprintf(&out, "request: %s\n", recordedBoundary.ReplaceAllString(request, "excerpt-BOUNDARY"))
			}
			for line := range strings.Lines(logs.String()) {
				fmt.Fprintf(&out, "log: %s", recordedTimes.ReplaceAllString(line, ""))
			}
			header, err := json.Marshal(rec.Header())
			require.NoError(t, err)
			fmt.Fprintf(&out, "response: %d %s\n%s\n", rec.Code, header, normalizeTimings(rec.Body.String()))
			return out.String()
		}
		plain := run("")
		record.WriteString(plain)
		// An empty list is the start of a conversation.
		for _, field := range []string{`,"history":[]`, `,"history":null`} {
			require.Equal(t, plain, run(field), field)
		}
	}
	const path = "testdata/query_without_history.txt"
	if os.Getenv("RECORD_QUERY_BASELINE") != "" {
		require.NoError(t, os.WriteFile(path, []byte(record.String()), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), record.String())
}

// normalizeTimings replaces the measured times of the stages with zero.
func normalizeTimings(body string) string {
	return regexp.MustCompile(`"stage_timings_ms":\{[^}]*\}`).ReplaceAllStringFunc(body, func(timings string) string {
		return recordedTimings.ReplaceAllString(timings, `"$1":0$2`)
	})
}
