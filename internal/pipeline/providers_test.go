package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/stretchr/testify/require"
)

func TestOpenAISynthesisPaths(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Synthetic answer [1].\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
				} else {
					_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"Synthetic answer [1]."},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`)
				}
			}))
			defer server.Close()
			cfg := &config.Config{LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", SynthesisTimeout: time.Second, SynthesisContextTokens: 2400}
			client, err := llm.NewOpenAIClient(cfg)
			require.NoError(t, err)
			amb := llm.NewAmbassador(cfg)
			amb.SetGenerator(client)
			qc := &QueryContext{OriginalQuery: "synthetic question", IncludeCitations: true, RetrievedChunks: []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "synthetic evidence"}, Score: .9}}}
			var deltas strings.Builder
			if stream {
				qc.Stream = &QueryStream{Context: func(context.Context) error { return nil }, Delta: func(_ context.Context, s string) error { deltas.WriteString(s); return nil }}
			}
			require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
			require.Equal(t, "stop", qc.FinishReason)
			require.EqualValues(t, 10, qc.TokenUsage.TotalTokens)
			require.Contains(t, qc.FinalAnswer, "Synthetic answer")
			require.Len(t, qc.Citations, 1)
			if stream {
				require.Equal(t, qc.FinalAnswer, deltas.String())
			}
		})
	}
}

func TestOpenAISynthesisAtTokenLimit(t *testing.T) {
	const (
		emptyStream   = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1024}}\n\ndata: [DONE]\n\n"
		partialStream = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Synthetic partial [1]\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1024}}\n\ndata: [DONE]\n\n"
	)
	for _, tc := range []struct {
		name    string
		stream  bool
		body    string
		empty   bool
		partial string
	}{
		{"null content", false, `{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"length"}],"usage":{"prompt_tokens":7,"completion_tokens":1024,"completion_tokens_details":{"reasoning_tokens":1024}}}`, true, ""},
		{"empty content", false, `{"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"length"}],"usage":{"prompt_tokens":7,"completion_tokens":1024}}`, true, ""},
		{"partial content", false, `{"choices":[{"index":0,"message":{"role":"assistant","content":"Synthetic partial [1]"},"finish_reason":"length"}],"usage":{"prompt_tokens":7,"completion_tokens":1024}}`, false, "Synthetic partial [1]"},
		{"stream without text", true, emptyStream, true, ""},
		{"stream partial", true, partialStream, false, "Synthetic partial [1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent struct {
				MaxTokens           *int `json:"max_tokens"`
				MaxCompletionTokens *int `json:"max_completion_tokens"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(raw, &sent))
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			cfg := &config.Config{LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", OpenAIChatTokenLimitField: config.OpenAIChatTokenLimitMaxCompletionTokens, SynthesisTimeout: time.Second, SynthesisContextTokens: 2400}
			client, err := llm.NewOpenAIClient(cfg)
			require.NoError(t, err)
			amb := llm.NewAmbassador(cfg)
			amb.SetGenerator(client)
			qc := &QueryContext{OriginalQuery: "synthetic question", IncludeCitations: true, RetrievedChunks: []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "synthetic evidence"}, Score: .9}}}
			var deltas strings.Builder
			if tc.stream {
				qc.Stream = &QueryStream{Context: func(context.Context) error { return nil }, Delta: func(_ context.Context, s string) error { deltas.WriteString(s); return nil }}
			}
			err = NewSynthesisStage(amb, cfg).Run(t.Context(), qc)
			require.Nil(t, sent.MaxTokens)
			require.NotNil(t, sent.MaxCompletionTokens)
			require.Equal(t, answerSynthesisMaxOutput, *sent.MaxCompletionTokens)
			if tc.empty {
				require.ErrorIs(t, err, ErrSynthesisEmpty)
				require.Empty(t, qc.FinalAnswer)
				return
			}
			require.NoError(t, err)
			require.Equal(t, string(llm.StopMaxTokens), qc.FinishReason)
			require.Equal(t, tc.partial, qc.FinalAnswer)
			require.EqualValues(t, 1024, qc.TokenUsage.OutputTokens)
			if tc.stream {
				require.Equal(t, tc.partial, deltas.String())
			} else {
				require.Empty(t, deltas.String())
			}
		})
	}
}
