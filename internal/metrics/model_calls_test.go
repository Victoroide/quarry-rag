package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stretchr/testify/require"
)

// modelSamples returns the samples of the model families, without their common prefix.
func modelSamples(t *testing.T, service *metrics.Service) []string {
	t.Helper()
	var text strings.Builder
	require.NoError(t, service.Registry.WriteText(&text))
	samples := []string{}
	for line := range strings.Lines(text.String()) {
		if sample, ok := strings.CutPrefix(strings.TrimSpace(line), "quarry_model_"); ok {
			samples = append(samples, sample)
		}
	}
	return samples
}

func bedrockStream(w io.Writer, events ...string) {
	encoder := eventstream.NewEncoder()
	for _, event := range events {
		name, payload, _ := strings.Cut(event, " ")
		message := eventstream.Message{Payload: []byte(payload)}
		message.Headers.Set(":message-type", eventstream.StringValue("event"))
		message.Headers.Set(":event-type", eventstream.StringValue(name))
		message.Headers.Set(":content-type", eventstream.StringValue("application/json"))
		_ = encoder.Encode(w, message)
	}
}

// bedrockEventsException answers a stream with an exception event.
func bedrockEventsException(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		message := eventstream.Message{Payload: []byte(`{"message":"synthetic"}`)}
		message.Headers.Set(":message-type", eventstream.StringValue("exception"))
		message.Headers.Set(":exception-type", eventstream.StringValue(name))
		message.Headers.Set(":content-type", eventstream.StringValue("application/json"))
		_ = eventstream.NewEncoder().Encode(w, message)
	}
}

func modelConfig(address string) *config.Config {
	return &config.Config{
		AWSRegion: "us-east-1", AWSAccessKeyID: "synthetic", AWSSecretKey: "synthetic", AWSMaxAttempts: 2,
		BedrockPrimaryModel: "synthetic-small", BedrockFallbackModel: "synthetic-large", BedrockEmbedModel: "synthetic-embed",
		OpenAIBaseURL: address, OpenAIChatModel: "synthetic-chat", OpenAIEmbeddingModel: "synthetic-embed",
		EmbeddingDimensions: 2, EmbedConcurrency: 1, EmbedTimeout: time.Minute,
		RerankBaseURL: address, RerankModel: "synthetic-rerank", RerankModelARN: "arn:synthetic",
	}
}

type modelCall func(ctx context.Context, cfg *config.Config, delta func(string) error) error

func openAIAnswer(stream bool) modelCall {
	return func(ctx context.Context, cfg *config.Config, delta func(string) error) error {
		client, err := llm.NewOpenAIClient(cfg)
		if err != nil {
			return err
		}
		if stream {
			_, err = client.Stream(ctx, llm.Request{}, delta)
		} else {
			_, err = client.Generate(ctx, llm.Request{})
		}
		return err
	}
}

func bedrockAnswer(model string, stream bool) modelCall {
	return func(ctx context.Context, cfg *config.Config, delta func(string) error) error {
		client, err := llm.NewClient(ctx, cfg)
		if err != nil {
			return err
		}
		if stream {
			_, err = client.ConverseStreamWithModelAndSystem(ctx, model, "", nil, 0, 0, delta)
		} else {
			_, err = client.ConverseWithModelAndSystem(ctx, model, "", nil, 0, 0)
		}
		return err
	}
}

func openAIEmbedding(ctx context.Context, cfg *config.Config, _ func(string) error) error {
	client, err := embedder.NewOpenAIEmbedder(cfg)
	if err == nil {
		_, err = client.Embed(ctx, "text")
	}
	return err
}

func bedrockEmbedding(ctx context.Context, cfg *config.Config, _ func(string) error) error {
	client, err := embedder.NewBedrockEmbedder(ctx, cfg)
	if err == nil {
		_, err = client.Embed(ctx, "text")
	}
	return err
}

var candidates = []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "first"}}, {Chunk: domain.Chunk{Text: "second"}}}

func httpRerank(ctx context.Context, cfg *config.Config, _ func(string) error) error {
	client, err := retriever.NewHTTPReranker(cfg)
	if err == nil {
		_, err = client.Rerank(ctx, "question", candidates)
	}
	return err
}

func bedrockRerank(ctx context.Context, cfg *config.Config, _ func(string) error) error {
	client, err := retriever.NewBedrockReranker(ctx, cfg)
	if err == nil {
		_, err = client.Rerank(ctx, "question", candidates)
	}
	return err
}

func TestModelCallsAndTokensCountOnce(t *testing.T) {
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	sse := func(events ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range events {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			}
		}
	}
	bedrockEvents := func(events ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			bedrockStream(w, events...)
		}
	}
	const (
		chat        = `{"choices":[{"index":0,"message":{"content":"answer"},"finish_reason":"stop"}]`
		converse    = `{"output":{"message":{"role":"assistant","content":[{"text":"answer"}]}},"stopReason":"end_turn"`
		vector      = `{"data":[{"index":0,"embedding":[0.5,0.5]}]`
		results     = `{"results":[{"index":0,"relevance_score":0.1},{"index":1,"relevance_score":0.9}]`
		bedrockRank = `{"results":[{"index":0,"relevanceScore":0.1},{"index":1,"relevanceScore":0.9}]}`
		text        = `{"choices":[{"index":0,"delta":{"content":"answer"}}]}`
		stop        = `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
		delta       = `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"answer"}}`
	)
	stopped := errors.New("synthetic stop")
	tests := []struct {
		name  string
		call  modelCall
		reply http.HandlerFunc
		delta func(string) error
		fails bool
		// requests is the number of HTTP requests, 1 when it is not set.
		requests int32
		want     []string
	}{
		{name: "OpenAI answer", call: openAIAnswer(false), reply: reply(200, chat+`,"usage":{"prompt_tokens":11,"completion_tokens":3}}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="completed"} 1`,
			`tokens_total{purpose="answer",model="configured",direction="input"} 11`,
			`tokens_total{purpose="answer",model="configured",direction="output"} 3`,
		}},
		{name: "OpenAI answer without usage", call: openAIAnswer(false), reply: reply(200, chat+`}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="completed"} 1`,
		}},
		{name: "OpenAI answer with negative usage", call: openAIAnswer(false), reply: reply(200, chat+`,"usage":{"prompt_tokens":-11,"completion_tokens":3}}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="completed"} 1`,
			`tokens_total{purpose="answer",model="configured",direction="output"} 3`,
		}},
		{name: "OpenAI answer that cannot be used", call: openAIAnswer(false), fails: true, reply: reply(200, `{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":3}}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="failed"} 1`,
			`tokens_total{purpose="answer",model="configured",direction="input"} 11`,
			`tokens_total{purpose="answer",model="configured",direction="output"} 3`,
		}},
		{name: "OpenAI answer at the rate limit", call: openAIAnswer(false), fails: true, reply: reply(429, `{}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="throttled"} 1`,
		}},
		{name: "OpenAI answer of an overloaded model", call: openAIAnswer(false), fails: true, reply: reply(503, `{}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="throttled"} 1`,
		}},
		{name: "OpenAI answer refused by the provider", call: openAIAnswer(false), fails: true, reply: reply(400, `{}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="rejected"} 1`,
		}},
		{name: "OpenAI answer with a server error", call: openAIAnswer(false), fails: true, reply: reply(500, `{}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="failed"} 1`,
		}},
		{name: "OpenAI answer with a rate limit in the body", call: openAIAnswer(false), fails: true, reply: reply(200, `{"error":{"code":"rate_limit_exceeded"}}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="throttled"} 1`,
		}},
		{name: "OpenAI answer with another error in the body", call: openAIAnswer(false), fails: true, reply: reply(200, `{"error":{"code":"server_error"}}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="failed"} 1`,
		}},
		{name: "OpenAI stream with a rate limit in an event", call: openAIAnswer(true), fails: true, reply: sse(text, `{"error":{"type":"rate_limit_error"}}`), want: []string{
			`calls_total{purpose="answer",model="configured",result="throttled"} 1`,
		}},
		{name: "OpenAI stream with running totals", call: openAIAnswer(true), reply: sse(
			`{"choices":[{"index":0,"delta":{"content":"answer"}}],"usage":{"prompt_tokens":11,"completion_tokens":1}}`, stop,
			`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":3}}`, `[DONE]`), want: []string{
			`calls_total{purpose="answer",model="configured",result="completed"} 1`,
			`tokens_total{purpose="answer",model="configured",direction="input"} 11`,
			`tokens_total{purpose="answer",model="configured",direction="output"} 3`,
		}},
		{name: "OpenAI stream without an end", call: openAIAnswer(true), fails: true, reply: sse(text), want: []string{
			`calls_total{purpose="answer",model="configured",result="failed"} 1`,
		}},
		{name: "OpenAI stream stopped by the service", call: openAIAnswer(true), fails: true, delta: func(string) error { return stopped }, reply: sse(text, stop, `[DONE]`), want: []string{
			`calls_total{purpose="answer",model="configured",result="canceled"} 1`,
		}},
		{name: "Bedrock answer of the primary model", call: bedrockAnswer("synthetic-small", false), reply: reply(200, converse+`,"usage":{"inputTokens":11,"outputTokens":3,"totalTokens":14}}`), want: []string{
			`calls_total{purpose="answer",model="primary",result="completed"} 1`,
			`tokens_total{purpose="answer",model="primary",direction="input"} 11`,
			`tokens_total{purpose="answer",model="primary",direction="output"} 3`,
		}},
		{name: "Bedrock answer of the fallback model", call: bedrockAnswer("synthetic-large", false), reply: reply(200, converse+`,"usage":{"inputTokens":11,"outputTokens":3,"totalTokens":14}}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="completed"} 1`,
			`tokens_total{purpose="answer",model="fallback",direction="input"} 11`,
			`tokens_total{purpose="answer",model="fallback",direction="output"} 3`,
		}},
		{name: "Bedrock answer after retries of the SDK", call: bedrockAnswer("synthetic-large", false), fails: true, requests: 2, reply: reply(503, `{"message":"busy"}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="throttled"} 1`,
		}},
		{name: "Bedrock answer at the rate limit", call: bedrockAnswer("synthetic-large", false), fails: true, requests: 2, reply: reply(429, `{"message":"slow"}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="throttled"} 1`,
		}},
		{name: "Bedrock answer refused by the provider", call: bedrockAnswer("synthetic-large", false), fails: true, reply: reply(400, `{"message":"invalid"}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="rejected"} 1`,
		}},
		{name: "Bedrock answer with a server error", call: bedrockAnswer("synthetic-large", false), fails: true, requests: 2, reply: reply(500, `{"message":"broken"}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="failed"} 1`,
		}},
		{name: "Bedrock stream with a throttling event", call: bedrockAnswer("synthetic-large", true), fails: true, reply: bedrockEventsException("throttlingException"), want: []string{
			`calls_total{purpose="answer",model="fallback",result="throttled"} 1`,
		}},
		{name: "Bedrock stream", call: bedrockAnswer("synthetic-large", true), reply: bedrockEvents(delta, `messageStop {"stopReason":"end_turn"}`,
			`metadata {"usage":{"inputTokens":11,"outputTokens":3,"totalTokens":14}}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="completed"} 1`,
			`tokens_total{purpose="answer",model="fallback",direction="input"} 11`,
			`tokens_total{purpose="answer",model="fallback",direction="output"} 3`,
		}},
		{name: "Bedrock stream without an end after its report", call: bedrockAnswer("synthetic-large", true), fails: true, reply: bedrockEvents(delta,
			`metadata {"usage":{"inputTokens":11,"outputTokens":3,"totalTokens":14}}`), want: []string{
			`calls_total{purpose="answer",model="fallback",result="failed"} 1`,
			`tokens_total{purpose="answer",model="fallback",direction="input"} 11`,
			`tokens_total{purpose="answer",model="fallback",direction="output"} 3`,
		}},
		{name: "Bedrock stream stopped by the service", call: bedrockAnswer("synthetic-large", true), fails: true, delta: func(string) error { return stopped }, reply: bedrockEvents(delta), want: []string{
			`calls_total{purpose="answer",model="fallback",result="canceled"} 1`,
		}},
		{name: "OpenAI embedding", call: openAIEmbedding, reply: reply(200, vector+`,"usage":{"prompt_tokens":7,"total_tokens":7}}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="completed"} 1`,
			`tokens_total{purpose="embedding",model="configured",direction="input"} 7`,
		}},
		{name: "OpenAI embedding with an unknown form of usage", call: openAIEmbedding, reply: reply(200, vector+`,"usage":["7"]}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="completed"} 1`,
		}},
		{name: "OpenAI embedding of a wrong length", call: openAIEmbedding, fails: true, reply: reply(200, `{"data":[{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":7}}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="failed"} 1`,
			`tokens_total{purpose="embedding",model="configured",direction="input"} 7`,
		}},
		{name: "OpenAI embedding at the rate limit", call: openAIEmbedding, fails: true, reply: reply(429, `{}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="throttled"} 1`,
		}},
		{name: "OpenAI embedding refused by the provider", call: openAIEmbedding, fails: true, reply: reply(401, `{}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="rejected"} 1`,
		}},
		{name: "Bedrock embedding at the rate limit", call: bedrockEmbedding, fails: true, requests: 2, reply: reply(429, `{"message":"slow"}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="throttled"} 1`,
		}},
		{name: "Bedrock embedding refused by the provider", call: bedrockEmbedding, fails: true, reply: reply(400, `{"message":"invalid"}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="rejected"} 1`,
		}},
		{name: "Bedrock embedding", call: bedrockEmbedding, reply: reply(200, `{"embedding":[0.5,0.5],"inputTextTokenCount":7}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="completed"} 1`,
			`tokens_total{purpose="embedding",model="configured",direction="input"} 7`,
		}},
		{name: "Bedrock embedding without a count", call: bedrockEmbedding, reply: reply(200, `{"embedding":[0.5,0.5]}`), want: []string{
			`calls_total{purpose="embedding",model="configured",result="completed"} 1`,
		}},
		{name: "HTTP reranking", call: httpRerank, reply: reply(200, results+`,"usage":{"total_tokens":9}}`), want: []string{
			`calls_total{purpose="reranking",model="configured",result="completed"} 1`,
			`tokens_total{purpose="reranking",model="configured",direction="input"} 9`,
		}},
		{name: "HTTP reranking that cannot be used", call: httpRerank, fails: true, reply: reply(200, `{"results":[]}`), want: []string{
			`calls_total{purpose="reranking",model="configured",result="failed"} 1`,
		}},
		{name: "HTTP reranking at the rate limit", call: httpRerank, fails: true, reply: reply(429, `{}`), want: []string{
			`calls_total{purpose="reranking",model="configured",result="throttled"} 1`,
		}},
		{name: "HTTP reranking refused by the provider", call: httpRerank, fails: true, reply: reply(400, `{}`), want: []string{
			`calls_total{purpose="reranking",model="configured",result="rejected"} 1`,
		}},
		{name: "Bedrock reranking at the rate limit", call: bedrockRerank, fails: true, requests: 2, reply: reply(429, `{"message":"slow"}`), want: []string{
			`calls_total{purpose="reranking",model="configured",result="throttled"} 1`,
		}},
		{name: "Bedrock reranking refused by the provider", call: bedrockRerank, fails: true, reply: reply(400, `{"message":"invalid"}`), want: []string{
			`calls_total{purpose="reranking",model="configured",result="rejected"} 1`,
		}},
		{name: "Bedrock reranking", call: bedrockRerank, reply: reply(200, bedrockRank), want: []string{
			`calls_total{purpose="reranking",model="configured",result="completed"} 1`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				tt.reply(w, r)
			}))
			defer srv.Close()
			t.Setenv("AWS_ENDPOINT_URL", srv.URL)
			service := metrics.NewService(nil)
			delta := tt.delta
			if delta == nil {
				delta = func(string) error { return nil }
			}
			err := tt.call(metrics.WithService(t.Context(), service), modelConfig(srv.URL), delta)
			require.Equal(t, tt.fails, err != nil, "%v", err)
			require.Equal(t, max(1, tt.requests), requests.Load())
			require.Equal(t, tt.want, modelSamples(t, service))
		})
	}
}

// everyCall lists one call of each provider client.
var everyCall = map[string]struct {
	call   modelCall
	labels string
}{
	"OpenAI answer":     {openAIAnswer(false), `purpose="answer",model="configured"`},
	"OpenAI stream":     {openAIAnswer(true), `purpose="answer",model="configured"`},
	"Bedrock answer":    {bedrockAnswer("synthetic-large", false), `purpose="answer",model="fallback"`},
	"Bedrock stream":    {bedrockAnswer("synthetic-large", true), `purpose="answer",model="fallback"`},
	"OpenAI embedding":  {openAIEmbedding, `purpose="embedding",model="configured"`},
	"Bedrock embedding": {bedrockEmbedding, `purpose="embedding",model="configured"`},
	"HTTP reranking":    {httpRerank, `purpose="reranking",model="configured"`},
	"Bedrock reranking": {bedrockRerank, `purpose="reranking",model="configured"`},
}

func TestModelCallsThatEndEarly(t *testing.T) {
	for name, tt := range everyCall {
		for result, end := range map[string]func(context.Context) (context.Context, context.CancelFunc){
			"canceled": context.WithCancel,
			"timeout": func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 200*time.Millisecond)
			},
		} {
			t.Run(name+" "+result, func(t *testing.T) {
				service := metrics.NewService(nil)
				ctx, cancel := end(metrics.WithService(t.Context(), service))
				defer cancel()
				srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if result == "canceled" {
						cancel()
					}
					<-r.Context().Done()
				}))
				defer srv.Close()
				t.Setenv("AWS_ENDPOINT_URL", srv.URL)
				require.Error(t, tt.call(ctx, modelConfig(srv.URL), func(string) error { return nil }))
				require.Equal(t, []string{`calls_total{` + tt.labels + `,result="` + result + `"} 1`}, modelSamples(t, service))
			})
		}
	}
}

// A call that ends before its request leaves the service costs nothing.
func TestModelCallsWithoutARequestAreNotCounted(t *testing.T) {
	for name, tt := range everyCall {
		for reason, prepare := range map[string]func(context.Context) context.Context{
			"canceled before": func(ctx context.Context) context.Context {
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				return ctx
			},
			"evidence no longer visible": func(ctx context.Context) context.Context {
				return domain.WithEvidenceCheck(ctx, func(context.Context) error { return domain.ErrEvidenceCheck })
			},
		} {
			if strings.HasSuffix(name, "embedding") && strings.HasPrefix(reason, "evidence") {
				continue // An embedding carries the question or the document itself.
			}
			t.Run(name+" "+reason, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a request was sent") }))
				defer srv.Close()
				t.Setenv("AWS_ENDPOINT_URL", srv.URL)
				service := metrics.NewService(nil)
				require.Error(t, tt.call(prepare(metrics.WithService(t.Context(), service)), modelConfig(srv.URL), func(string) error { return nil }))
				require.Empty(t, modelSamples(t, service))
			})
		}
	}
}

func TestModelCallResultFollowsTheClassOfTheError(t *testing.T) {
	plain := errors.New("synthetic")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, "completed"},
		{"plain error", plain, "failed"},
		{"failed", domain.ModelFailed(plain), "failed"},
		{"provider timeout", fmt.Errorf("call: %w", domain.ErrUpstreamTimeout), "failed"},
		{"throttled", domain.ModelThrottled(plain), "throttled"},
		{"throttled with a wait", fmt.Errorf("call: %w", domain.UpstreamThrottled(time.Second)), "throttled"},
		{"rejected", fmt.Errorf("call: %w", domain.ErrModelRejected), "rejected"},
		{"embedding rejected", domain.RejectedEmbedding(plain), "rejected"},
		{"embedding input refused", domain.RefusedEmbeddingInput(plain), "rejected"},
		{"deadline", fmt.Errorf("call: %w", context.DeadlineExceeded), "timeout"},
		{"deadline of a throttled call", domain.ModelThrottled(context.DeadlineExceeded), "timeout"},
		{"canceled", context.Canceled, "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := metrics.NewService(nil)
			ctx, call := metrics.StartModelCall(metrics.WithService(t.Context(), service), metrics.PurposeAnswer, metrics.ModelConfigured)
			metrics.ModelRequestSent(ctx)
			call.End(ctx, tc.err)
			require.Equal(t, []string{fmt.Sprintf(`calls_total{purpose="answer",model="configured",result=%q} 1`, tc.want)}, modelSamples(t, service))
		})
	}
}
