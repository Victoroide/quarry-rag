package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	throttledBody = `{"error":"upstream_throttled","message":"upstream service is busy"}`
	timeoutBody   = `{"error":"timeout","message":"query processing timed out"}`
	pipelineBody  = `{"error":"pipeline","message":"query processing failed"}`
)

// providerAnswer is the query answer that a provider failure must produce.
type providerAnswer struct {
	status int
	retry  string
	body   string
}

var (
	answerThrottled = providerAnswer{http.StatusServiceUnavailable, "2", throttledBody}
	answerTimeout   = providerAnswer{http.StatusGatewayTimeout, "", timeoutBody}
	answerPipeline  = providerAnswer{http.StatusInternalServerError, "", pipelineBody}
)

// providerFailure is one provider answer. A status of 0 closes the connection,
// and an empty code is an answer that carries no Bedrock error type.
type providerFailure struct {
	status int
	code   string
	want   providerAnswer
}

func (f providerFailure) String() string {
	return fmt.Sprintf("%d %s", f.status, f.code)
}

var bedrockFailures = []providerFailure{
	{400, "ServiceQuotaExceededException", answerThrottled},
	{429, "ThrottlingException", answerThrottled},
	{429, "TooManyRequestsException", answerThrottled},
	{429, "ModelNotReadyException", answerThrottled},
	{429, "", answerThrottled},
	{503, "ServiceUnavailableException", answerThrottled},
	{503, "", answerThrottled},
	{408, "ModelTimeoutException", answerTimeout},
	{408, "RequestTimeoutException", answerTimeout},
	{408, "", answerTimeout},
	{504, "", answerTimeout},
	{409, "ConflictException", answerPipeline},
	{424, "ModelErrorException", answerPipeline},
	{500, "InternalServerException", answerPipeline},
	{500, "", answerPipeline},
	{502, "", answerPipeline},
	{0, "", answerPipeline},
}

var openAIFailures = []providerFailure{
	{429, "", answerThrottled},
	{503, "", answerThrottled},
	{408, "", answerTimeout},
	{504, "", answerTimeout},
	{409, "", answerPipeline},
	{424, "", answerPipeline},
	{500, "", answerPipeline},
	{502, "", answerPipeline},
	{0, "", answerPipeline},
}

const privateProviderDetail = "private provider detail"

// failureServer answers every request with the failure and records the request paths.
func failureServer(t *testing.T, failure providerFailure, openAI bool) (*httptest.Server, *rejectionEndpoint) {
	t.Helper()
	endpoint := &rejectionEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint.record(r)
		switch {
		case failure.status == 0:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case openAI:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(failure.status)
			_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, privateProviderDetail)
		case failure.code == "":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(failure.status)
			_, _ = fmt.Fprintf(w, "<html>%s</html>", privateProviderDetail)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Amzn-Errortype", failure.code)
			w.WriteHeader(failure.status)
			_, _ = fmt.Fprintf(w, `{"message":%q}`, privateProviderDetail)
		}
	}))
	t.Cleanup(server.Close)
	return server, endpoint
}

func failureConfig(provider, url string, attempts int) *config.Config {
	return &config.Config{
		MaxChunksPerQuery: 10, QueryTimeout: time.Minute, SynthesisTimeout: 30 * time.Second, EmbedTimeout: 15 * time.Second,
		LLMProvider: provider, EmbeddingProvider: provider,
		AWSRegion: "us-east-1", AWSAccessKeyID: "test-key", AWSSecretKey: "test-secret", AWSMaxAttempts: attempts,
		BedrockPrimaryModel: "primary-model", BedrockFallbackModel: "fallback-model", SynthesisModel: "primary",
		BedrockEmbedModel: "amazon.titan-embed-text-v2:0", OpenAIBaseURL: url, OpenAIChatModel: "chat", OpenAIEmbeddingModel: "embed",
		EmbeddingDimensions: 8, EmbedConcurrency: 1,
	}
}

func failureProfile(t *testing.T, provider, model string) *embeddinginput.Profile {
	t.Helper()
	path := t.TempDir() + "/profile.json"
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"provider":%q,"model":%q,"revision":"0","max_characters":600}`, provider, model)), 0o600))
	profile, err := embeddinginput.Load(path, embeddinginput.Target{Provider: provider, Model: model})
	require.NoError(t, err)
	return profile
}

// failureHandler builds a query handler in which the failing call talks to the
// endpoint. For an embedding failure the synthesis client uses the same
// endpoint, so that a synthesis request after a failed embedding would show.
func failureHandler(t *testing.T, provider, call, url string, attempts int) http.HandlerFunc {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", url)
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	cfg := failureConfig(provider, url, attempts)
	var emb domain.EmbeddingProvider = embedder.NewFakeEmbedder(cfg.EmbeddingDimensions)
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(llm.NewFakeConverser())
	if call == "embedding+profile" {
		model := cfg.BedrockEmbedModel
		if provider == "openai" {
			model = cfg.OpenAIEmbeddingModel
		}
		cfg.EmbeddingInputProfile = failureProfile(t, provider, model)
	}
	var err error
	if call != "synthesis" {
		if provider == "openai" {
			emb, err = embedder.NewOpenAIEmbedder(cfg)
		} else {
			emb, err = embedder.NewBedrockEmbedder(t.Context(), cfg)
		}
		require.NoError(t, err)
	}
	if provider == "openai" {
		var client *llm.OpenAIClient
		client, err = llm.NewOpenAIClient(cfg)
		require.NoError(t, err)
		amb.SetGenerator(client)
	} else {
		var client *llm.Client
		client, err = llm.NewClient(t.Context(), cfg)
		require.NoError(t, err)
		amb.SetClient(client)
	}
	chunks := []domain.ScoredChunk{{Chunk: domain.Chunk{ID: "chunk", DocumentID: "document", Index: 4, Text: "Archive evidence"}, Score: .9}}
	return QueryHandler(retriever.NewRetriever(citationQueryStore{chunks: chunks}, emb, .7, 10), amb, cfg, nil)
}

// loggedAPIError returns the api_error attribute of the failure log, or "".
func loggedAPIError(t *testing.T, logs string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(logs, "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == "query processing failed" {
			found = append(found, fmt.Sprint(entry["api_error"]))
		}
	}
	require.Len(t, found, 1, "one failure log expected: %s", logs)
	return found[0]
}

// requireProviderAnswer checks the answer of a query whose provider failed.
// A streamed query only has events once the embedding has succeeded, so a
// failed embedding is a plain JSON answer in both modes.
func requireProviderAnswer(t *testing.T, rec *httptest.ResponseRecorder, want providerAnswer, eventStream bool) {
	t.Helper()
	require.NotContains(t, rec.Body.String(), privateProviderDetail)
	for _, private := range []string{"primary-model", "fallback-model", "chat", "embed"} {
		require.NotContains(t, rec.Body.String(), `"`+private+`"`)
	}
	if !eventStream {
		require.Equal(t, want.status, rec.Code, rec.Body.String())
		require.Equal(t, want.retry, rec.Header().Get("Retry-After"))
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		require.JSONEq(t, want.body, rec.Body.String())
		return
	}
	requireQueryResponseHeaders(t, rec, http.StatusOK, "text/event-stream")
	events := recordedEvents(t, rec.Body.String())
	require.Len(t, events, 2)
	require.Equal(t, "context", events[0].name)
	require.Equal(t, "error", events[1].name)
	data, err := json.Marshal(events[1].data)
	require.NoError(t, err)
	require.JSONEq(t, want.body, string(data))
	require.Empty(t, rec.Header().Get("Retry-After"))
}

func wantedCode(t *testing.T, want providerAnswer) string {
	t.Helper()
	var body APIError
	require.NoError(t, json.Unmarshal([]byte(want.body), &body))
	return body.Error
}

func TestQueryTemporaryProviderFailures(t *testing.T) {
	for _, provider := range []string{"bedrock", "openai"} {
		failures := bedrockFailures
		if provider == "openai" {
			failures = openAIFailures
		}
		for _, call := range []string{"synthesis", "embedding", "embedding+profile"} {
			for _, failure := range failures {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%t", provider, call, failure, stream), func(t *testing.T) {
						server, endpoint := failureServer(t, failure, provider == "openai")
						h := failureHandler(t, provider, call, server.URL, 1)
						rec, logs := rejectedQuery(t, h, stream, false)
						// A failed synthesis comes after the context event of a streamed query.
						requireProviderAnswer(t, rec, failure.want, stream && call == "synthesis")
						require.Len(t, endpoint.requests(), 1, "one attempt allowed: one provider request")
						require.Equal(t, wantedCode(t, failure.want), loggedAPIError(t, logs))
					})
				}
			}
		}
	}
}

func TestQueryTemporaryStreamEvents(t *testing.T) {
	for _, tc := range []struct {
		event string
		want  providerAnswer
	}{
		{"throttlingException", answerThrottled},
		{"serviceUnavailableException", answerThrottled},
		{"modelStreamErrorException", answerPipeline},
		{"internalServerException", answerPipeline},
		{"cut", answerPipeline},
	} {
		for _, afterText := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after_text=%t", tc.event, afterText), func(t *testing.T) {
				cfg := failureConfig("bedrock", "", 2)
				h, endpoint := bedrockRejectionHandler(t, cfg, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
					if afterText {
						_, _ = w.Write(rejectionFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"partial"}}`))
					}
					if tc.event != "cut" {
						_, _ = w.Write(rejectionFrame(t, "exception", tc.event, fmt.Sprintf(`{"message":%q}`, privateProviderDetail)))
					}
				})
				rec, logs := rejectedQuery(t, h, true, false)
				requireQueryResponseHeaders(t, rec, http.StatusOK, "text/event-stream")
				events := recordedEvents(t, rec.Body.String())
				names := []string{"context", "error"}
				if afterText {
					names = []string{"context", "delta", "error"}
				}
				require.Len(t, events, len(names))
				for i, name := range names {
					require.Equal(t, name, events[i].name)
				}
				data, err := json.Marshal(events[len(events)-1].data)
				require.NoError(t, err)
				require.JSONEq(t, tc.want.body, string(data))
				require.NotContains(t, rec.Body.String(), privateProviderDetail)
				require.Len(t, endpoint.requests(), 1, "an error inside an open stream is not retried")
				require.Equal(t, wantedCode(t, tc.want), loggedAPIError(t, logs))
			})
		}
	}
}

func TestUnavailableModelIsRetriedOnTheSameModel(t *testing.T) {
	for _, route := range []struct{ setting, model string }{{"primary", "primary-model"}, {"fallback", "fallback-model"}} {
		t.Run(route.setting, func(t *testing.T) {
			cfg := failureConfig("bedrock", "", 2)
			cfg.SynthesisModel = route.setting
			h, endpoint := bedrockRejectionHandler(t, cfg, bedrockStatusError(503, "ServiceUnavailableException"))
			rec, _ := rejectedQuery(t, h, false, false)
			requireProviderAnswer(t, rec, answerThrottled, false)
			paths := endpoint.requests()
			require.Len(t, paths, 2, "the SDK repeats the request once")
			for _, path := range paths {
				require.Contains(t, path, "/model/"+route.model+"/")
			}
		})
	}
}

func awsResponseError(code int, cause error) error {
	return &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}},
		Err:      cause,
	}
}

func TestProviderFailurePrecedence(t *testing.T) {
	unavailable := awsResponseError(http.StatusServiceUnavailable, errors.New("operation error"))
	timedOut := awsResponseError(http.StatusRequestTimeout, errors.New("operation error"))
	for _, tc := range []struct {
		name string
		err  error
		want providerAnswer
		none bool
	}{
		{"canceled wins over a 503", fmt.Errorf("%w: %w", context.Canceled, unavailable), providerAnswer{}, true},
		{"deadline wins over a 503", fmt.Errorf("%w: %w", context.DeadlineExceeded, unavailable), answerTimeout, false},
		{"503 beats a failed count", fmt.Errorf("%w: %w", pipeline.ErrSynthesisCountFailed, unavailable), answerThrottled, false},
		{"408 beats a failed count", fmt.Errorf("%w: %w", pipeline.ErrSynthesisCountFailed, timedOut), answerTimeout, false},
		{"a failed count alone", fmt.Errorf("%w: %w", pipeline.ErrSynthesisCountFailed, awsResponseError(http.StatusForbidden, errors.New("denied"))), providerAnswer{http.StatusBadGateway, "", `{"error":"synthesis","message":"synthesis input counting failed"}`}, false},
		{"model not ready without a status", &smithy.GenericAPIError{Code: "ModelNotReadyException"}, answerThrottled, false},
		{"unavailable without a status", &smithy.GenericAPIError{Code: "ServiceUnavailableException"}, answerThrottled, false},
		{"unavailable stream event", fmt.Errorf("llm: stream: %w", &smithy.GenericAPIError{Code: "ServiceUnavailableException"}), answerThrottled, false},
		{"timeout sentinel", fmt.Errorf("openai: HTTP status 504: %w", domain.ErrUpstreamTimeout), answerTimeout, false},
		{"429 without a code", awsResponseError(http.StatusTooManyRequests, errors.New("operation error")), answerThrottled, false},
		{"504", awsResponseError(http.StatusGatewayTimeout, errors.New("operation error")), answerTimeout, false},
		{"throttling beats a timeout", fmt.Errorf("%w: %w", domain.ErrUpstreamThrottled, domain.ErrUpstreamTimeout), answerThrottled, false},
		{"409", awsResponseError(http.StatusConflict, errors.New("operation error")), answerPipeline, false},
		{"424", awsResponseError(http.StatusFailedDependency, errors.New("operation error")), answerPipeline, false},
		{"500", awsResponseError(http.StatusInternalServerError, errors.New("operation error")), answerPipeline, false},
		{"502", awsResponseError(http.StatusBadGateway, errors.New("operation error")), answerPipeline, false},
		{"model stream error code", &smithy.GenericAPIError{Code: "ModelStreamErrorException"}, answerPipeline, false},
		{"internal server error code", &smithy.GenericAPIError{Code: "InternalServerException"}, answerPipeline, false},
		{"connection failure", errors.New("openai: HTTP request failed"), answerPipeline, false},
		{"vector store exhausted", status.Error(codes.ResourceExhausted, "busy"), answerThrottled, false},
		{"vector store unavailable", status.Error(codes.Unavailable, "down"), answerPipeline, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, retry, body := queryErrorResponse(tc.err)
			if tc.none {
				require.Zero(t, code)
				return
			}
			require.Equal(t, tc.want.status, code)
			require.Equal(t, tc.want.retry, retry)
			encoded, err := json.Marshal(body)
			require.NoError(t, err)
			require.JSONEq(t, tc.want.body, string(encoded))
		})
	}
}
