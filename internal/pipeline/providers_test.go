package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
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

// The numbers in the reasoning that a server sends inside the answer name no source.
func TestOpenAIInlineReasoningNamesNoCitation(t *testing.T) {
	const want = "The pressure is 3 bar [1]."
	content, err := json.Marshal("<think>Excerpt [2] says 5 bar.</think>\n\n" + want)
	require.NoError(t, err)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", content)
				} else {
					_, _ = fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"content":%s},"finish_reason":"stop"}]}`, content)
				}
			}))
			defer server.Close()
			cfg := &config.Config{LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", SynthesisTimeout: 10 * time.Second, SynthesisContextTokens: 2400}
			client, err := llm.NewOpenAIClient(cfg)
			require.NoError(t, err)
			amb := llm.NewAmbassador(cfg)
			amb.SetGenerator(client)
			qc := &QueryContext{OriginalQuery: "What is the pressure?", IncludeCitations: true, RetrievedChunks: citationEvidence("The pressure is 3 bar.", "KX-100 needs 5 bar.")}
			var deltas strings.Builder
			if stream {
				qc.Stream = &QueryStream{Context: func(context.Context) error { return nil }, Delta: func(_ context.Context, s string) error { deltas.WriteString(s); return nil }}
			}
			require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
			require.Len(t, qc.Excerpts, 2)
			require.Equal(t, want, qc.FinalAnswer)
			require.Len(t, qc.Citations, 1)
			require.Equal(t, 1, qc.Citations[0].Excerpt)
			if stream {
				require.Equal(t, want, deltas.String())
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

var excerptMarker = regexp.MustCompile(`excerpt-[0-9a-f]{16}`)

// synthesisRequest runs one synthesis against a fake provider and returns the
// request it received, with the random excerpt marker masked, and the limit it
// carried.
func synthesisRequest(t *testing.T, provider string, stream bool, limit int) (body string, sentLimit int) {
	t.Helper()
	qc := &QueryContext{OriginalQuery: "synthetic question", IncludeCitations: true, RetrievedChunks: []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "synthetic evidence"}, Score: .9}}}
	if stream {
		qc.Stream = &QueryStream{Context: func(context.Context) error { return nil }, Delta: func(context.Context, string) error { return nil }}
	}
	cfg := &config.Config{LLMProvider: provider, SynthesisTimeout: time.Second, SynthesisContextTokens: 2400, SynthesisMaxOutputTokens: limit}
	amb := llm.NewAmbassador(cfg)
	if provider == "openai" {
		var raw []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var err error
			raw, err = io.ReadAll(r.Body)
			require.NoError(t, err)
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Answer [1].\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"Answer [1]."},"finish_reason":"stop"}]}`)
		}))
		defer server.Close()
		cfg.OpenAIBaseURL, cfg.OpenAIChatModel = server.URL, "chat"
		client, err := llm.NewOpenAIClient(cfg)
		require.NoError(t, err)
		amb.SetGenerator(client)
		require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
		var sent struct {
			MaxTokens int `json:"max_tokens"`
		}
		require.NoError(t, json.Unmarshal(raw, &sent))
		return excerptMarker.ReplaceAllString(string(raw), "excerpt-MARKER"), sent.MaxTokens
	}
	var sent struct {
		temperature float32
		maxTokens   int
	}
	output := &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonEndTurn,
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role: brtypes.ConversationRoleAssistant, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "Answer [1]."}},
		}},
	}
	double := &calibratedBedrockDouble{
		converseFn: func(_ context.Context, _, _ string, _ []brtypes.Message, temperature float32, maxTokens int) (*bedrockruntime.ConverseOutput, error) {
			sent.temperature, sent.maxTokens = temperature, maxTokens
			return output, nil
		},
		streamFn: func(_ context.Context, _, _ string, _ []brtypes.Message, temperature float32, maxTokens int, delta func(string) error) (*bedrockruntime.ConverseOutput, error) {
			sent.temperature, sent.maxTokens = temperature, maxTokens
			return output, delta("Answer [1].")
		},
	}
	amb.SetClient(double)
	require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
	require.NotNil(t, double.sent)
	text := flattenBedrockMessages(double.sent.messages)
	return excerptMarker.ReplaceAllString(fmt.Sprintf("%s|%s|%v|%s", double.sent.model, double.sent.system, sent.temperature, text), "excerpt-MARKER"), sent.maxTokens
}

func TestSynthesisOutputLimitRequest(t *testing.T) {
	for _, provider := range []string{"bedrock", "openai"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", provider, stream), func(t *testing.T) {
				unset, unsetLimit := synthesisRequest(t, provider, stream, 0)
				explicit, explicitLimit := synthesisRequest(t, provider, stream, 1024)
				require.Equal(t, 1024, unsetLimit)
				require.Equal(t, 1024, explicitLimit)
				require.Equal(t, unset, explicit, "an unset limit and 1024 must send the same request")
				if provider == "openai" {
					require.Contains(t, unset, `"max_tokens":1024`)
				}

				raised, raisedLimit := synthesisRequest(t, provider, stream, 25_000)
				require.Equal(t, 25_000, raisedLimit)
				if provider == "openai" {
					require.Contains(t, raised, `"max_tokens":25000`)
					raised = strings.Replace(raised, `"max_tokens":25000`, `"max_tokens":1024`, 1)
				}
				require.Equal(t, unset, raised, "only the limit may differ")
			})
		}
	}
}

func TestStrictSynthesisReservesOutputLimit(t *testing.T) {
	const window = 8192
	for _, tc := range []struct {
		limit        int
		wantInputMin int
	}{
		{1024, 6900}, // input budget 7168
		{2048, 5900}, // input budget 6144
		{4096, 3900}, // input budget 4096
	} {
		t.Run(fmt.Sprint(tc.limit), func(t *testing.T) {
			var sent struct {
				MaxTokens int `json:"max_tokens"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
				_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"Answer."},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":5}}`)
			}))
			defer server.Close()
			cfg := &config.Config{
				LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: "gpt-4-0613",
				SynthesisOpenAIDeployment: "chatml-v1|gpt-4-0613|" + server.URL, SynthesisInputProfile: "strict",
				SynthesisContextTokens: 20_000, SynthesisTimeout: 5 * time.Second, SynthesisMaxOutputTokens: tc.limit,
			}
			require.NoError(t, llm.ValidateSynthesisProfile(cfg))
			client, err := llm.NewOpenAIClient(cfg)
			require.NoError(t, err)
			amb := llm.NewAmbassador(cfg)
			amb.SetGenerator(client)
			qc := &QueryContext{
				OriginalQuery: "What is alpha?",
				RetrievedChunks: []domain.ScoredChunk{
					{Chunk: domain.Chunk{DocumentID: "doc", Index: 0, Text: strings.Repeat("alpha ", 4500)}, Score: .9},
					{Chunk: domain.Chunk{DocumentID: "doc", Index: 1, Text: strings.Repeat("beta ", 4500)}, Score: .8},
				},
			}
			require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
			require.Equal(t, tc.limit, sent.MaxTokens, "the request carries the limit")
			require.LessOrEqual(t, qc.ModelInputTokens+sent.MaxTokens, window, "input and limit fit the window")
			require.Greater(t, qc.ModelInputTokens, tc.wantInputMin, "the evidence uses the room the limit leaves")
		})
	}
}

func TestEmptySynthesisNamesItsReason(t *testing.T) {
	const length = `{"choices":[{"index":0,"message":{"content":null},"finish_reason":"length"}]}`
	const stop = `{"choices":[{"index":0,"message":{"content":""},"finish_reason":"stop"}]}`
	const lengthStream = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n"
	const stopStream = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	const refused = `{"choices":[{"index":0,"message":{"content":null,"refusal":"private refusal text"},"finish_reason":"stop"}]}`
	const refusedStream = "data: {\"choices\":[{\"index\":0,\"delta\":{\"refusal\":\"private refusal text\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	const filtered = `{"choices":[{"index":0,"message":{"content":null},"finish_reason":"content_filter"}]}`
	const filteredStream = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"content_filter\"}]}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name    string
		stream  bool
		body    string
		limit   int
		wantMsg string
	}{
		{"length", false, length, 4096, "synthesis returned no text: the model stopped at the limit of 4096 output tokens"},
		{"length streamed", true, lengthStream, 4096, "synthesis returned no text: the model stopped at the limit of 4096 output tokens"},
		{"length at the default", false, length, 0, "synthesis returned no text: the model stopped at the limit of 1024 output tokens"},
		{"stop", false, stop, 4096, "synthesis returned no text"},
		{"stop streamed", true, stopStream, 4096, "synthesis returned no text"},
		{"refusal", false, refused, 4096, "synthesis returned no text: the model refused to answer"},
		{"refusal streamed", true, refusedStream, 4096, "synthesis returned no text: the model refused to answer"},
		{"content filter", false, filtered, 4096, "synthesis returned no text: the provider filtered the answer"},
		{"content filter streamed", true, filteredStream, 4096, "synthesis returned no text: the provider filtered the answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			cfg := &config.Config{LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", SynthesisTimeout: time.Second, SynthesisContextTokens: 2400, SynthesisMaxOutputTokens: tc.limit}
			client, err := llm.NewOpenAIClient(cfg)
			require.NoError(t, err)
			amb := llm.NewAmbassador(cfg)
			amb.SetGenerator(client)
			qc := &QueryContext{OriginalQuery: "synthetic question", RetrievedChunks: []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "synthetic evidence"}, Score: .9}}}
			if tc.stream {
				qc.Stream = &QueryStream{Context: func(context.Context) error { return nil }, Delta: func(context.Context, string) error { return nil }}
			}
			err = NewSynthesisStage(amb, cfg).Run(t.Context(), qc)
			require.ErrorIs(t, err, ErrSynthesisEmpty)
			require.Equal(t, tc.wantMsg, err.Error())
			require.NotContains(t, err.Error(), "private")
		})
	}

	// Bedrock reports a filter or a guardrail as a stop reason of its own.
	for _, tc := range []struct {
		name    string
		reason  brtypes.StopReason
		wantMsg string
	}{
		{"bedrock limit", brtypes.StopReasonMaxTokens, "synthesis returned no text: the model stopped at the limit of 8000 output tokens"},
		{"bedrock content filter", brtypes.StopReasonContentFiltered, "synthesis returned no text: the provider filtered the answer"},
		{"bedrock guardrail", brtypes.StopReasonGuardrailIntervened, "synthesis returned no text: a guardrail stopped the answer"},
		{"bedrock end of turn", brtypes.StopReasonEndTurn, "synthesis returned no text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{LLMProvider: "bedrock", SynthesisTimeout: time.Second, SynthesisContextTokens: 2400, SynthesisMaxOutputTokens: 8000}
			double := &calibratedBedrockDouble{converseFn: func(context.Context, string, string, []brtypes.Message, float32, int) (*bedrockruntime.ConverseOutput, error) {
				return &bedrockruntime.ConverseOutput{
					StopReason: tc.reason,
					Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
						Role: brtypes.ConversationRoleAssistant, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: " "}},
					}},
				}, nil
			}}
			amb := llm.NewAmbassador(cfg)
			amb.SetClient(double)
			qc := &QueryContext{OriginalQuery: "synthetic question", RetrievedChunks: []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "synthetic evidence"}, Score: .9}}}
			err := NewSynthesisStage(amb, cfg).Run(t.Context(), qc)
			require.ErrorIs(t, err, ErrSynthesisEmpty)
			require.Equal(t, tc.wantMsg, err.Error())
		})
	}
}
