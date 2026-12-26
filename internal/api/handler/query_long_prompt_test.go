package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/stretchr/testify/require"
)

// A model server with a window of 4,096 tokens refuses the default prompt. The query
// is answered anyway, and the next one makes a single call.
func TestAQueryIsAnsweredByAModelWithASmallWindow(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var excerpts []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				sent := strings.Count(string(body), "Passage ")
				excerpts = append(excerpts, sent)
				switch {
				case sent > 4:
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"message":"request (5012 tokens) exceeds the available context size (4096 tokens), try increasing it","type":"invalid_request_error","param":null,"code":null}}`)
				case stream:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":3000,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
				default:
					_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"content":"Answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3000,"completion_tokens":5}}`)
				}
			}))
			defer server.Close()
			ask, service := longQueries(t, server.URL, stream, strings.Repeat("a", 1990))
			for range 2 {
				var answer struct {
					ContextChunks int                   `json:"context_chunks"`
					ScoredChunks  []ScoredChunkResponse `json:"scored_chunks"`
					TokenUsage    domain.TokenUsage     `json:"token_usage"`
				}
				var err error
				body := ask().Body.Bytes()
				if stream {
					events := recordedEvents(t, string(body))
					require.Len(t, events, 3)
					require.Equal(t, []string{"context", "delta", "done"}, []string{events[0].name, events[1].name, events[2].name})
					events[0].data["token_usage"] = events[2].data["token_usage"]
					body, err = json.Marshal(events[0].data)
					require.NoError(t, err)
				}
				require.NoError(t, json.Unmarshal(body, &answer))
				require.Equal(t, 4, answer.ContextChunks)
				require.Len(t, answer.ScoredChunks, 10)
				read := 0
				for _, chunk := range answer.ScoredChunks {
					if chunk.Excerpt > 0 {
						read++
					}
				}
				require.Equal(t, 4, read, "only passages that the model read have an excerpt")
				require.Equal(t, domain.TokenUsage{InputTokens: 3000, OutputTokens: 5, TotalTokens: 3005}, answer.TokenUsage)
			}
			require.Equal(t, []int{8, 4, 4}, excerpts)

			var text strings.Builder
			require.NoError(t, service.Registry.WriteText(&text))
			require.Contains(t, text.String(), `quarry_model_calls_total{purpose="answer",model="configured",result="rejected"} 1`)
			require.Contains(t, text.String(), `quarry_model_calls_total{purpose="answer",model="configured",result="completed"} 2`)
			require.Contains(t, text.String(), `quarry_model_tokens_total{purpose="answer",model="configured",direction="input"} 6000`)
			require.Equal(t, map[string]string{"completed": "2"}, queryOutcomes(t, service))
		})
	}
}

// longQueries asks a question about ten long passages. The model server is at url.
func longQueries(t *testing.T, url string, stream bool, passage string) (func() *httptest.ResponseRecorder, *metrics.Service) {
	t.Helper()
	cfg := streamQueryConfig()
	cfg.LLMProvider, cfg.OpenAIBaseURL, cfg.OpenAIChatModel = "openai", url, "chat"
	cfg.SynthesisContextTokens, cfg.SynthesisContextRepeatTokens = config.DefaultSynthesisContextTokens, 2400
	client, err := llm.NewOpenAIClient(cfg)
	require.NoError(t, err)
	amb := llm.NewAmbassador(cfg)
	amb.SetGenerator(client)
	chunks := make([]domain.ScoredChunk, 10)
	for i := range chunks {
		text := fmt.Sprintf("Passage %d ", i) + passage
		chunks[i] = domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(fmt.Sprint(i)), DocumentID: "document", Index: i, Text: text}, Score: .9}
	}
	service := metrics.NewService(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /query", QueryHandler(retriever.NewRetriever(citationQueryStore{chunks: chunks}, embedder.NewFakeEmbedder(8), .7, 10), amb, cfg, nil))
	ask := func() *httptest.ResponseRecorder {
		r := streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`)
		if !stream {
			r.Header.Del("Accept")
		}
		rec := httptest.NewRecorder()
		middleware.Metrics(mux, service).ServeHTTP(rec, r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec
	}
	return ask, service
}

// Ollama cuts a prompt above the window for some models and reports what is left. A
// whole answer is made again, a stream has sent its text already.
func TestAQueryWithACutPromptIsAnsweredWithFewerExcerpts(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var excerpts []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				sent := strings.Count(string(body), "Passage ")
				excerpts = append(excerpts, sent)
				answer, tokens := "Answer", 3080
				if sent > 5 { // The fifth passage is shortened to fit into 2,400.
					answer, tokens = "Off the subject", 2051
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n", answer, tokens)
					return
				}
				_, _ = fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":5}}`, answer, tokens)
			}))
			defer server.Close()
			ask, _ := longQueries(t, server.URL, stream, strings.Repeat("The archive opens at nine. ", 74)[:1990])
			first, second := ask().Body.String(), ask().Body.String()
			require.Contains(t, second, "Answer")
			require.Contains(t, second, `"input_tokens":3080`)
			if stream {
				require.Contains(t, first, "Off the subject")
				require.Equal(t, []int{8, 5}, excerpts)
				return
			}
			require.NotContains(t, first, "Off the subject")
			require.Contains(t, first, `"input_tokens":3080`)
			require.Equal(t, []int{8, 5, 5}, excerpts)
		})
	}
}
