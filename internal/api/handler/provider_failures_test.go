package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	throttledBody = `{"error":"upstream_throttled","message":"upstream service is busy"}`
	timeoutBody   = `{"error":"timeout","message":"query processing timed out"}`
	failedBody    = `{"error":"model_failed","message":"request to the model provider failed"}`
	pipelineBody  = `{"error":"pipeline","message":"query processing failed"}`
	noTextBody    = `{"error":"synthesis","message":"answer synthesis returned no text"}`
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
	answerFailed    = providerAnswer{http.StatusBadGateway, "", failedBody}
	answerPipeline  = providerAnswer{http.StatusInternalServerError, "", pipelineBody}
	answerNoText    = providerAnswer{http.StatusBadGateway, "", noTextBody}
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
	{409, "ConflictException", answerFailed},
	{424, "ModelErrorException", answerFailed},
	{500, "InternalServerException", answerFailed},
	{500, "", answerFailed},
	{502, "", answerFailed},
	{0, "", answerFailed},
}

var openAIFailures = []providerFailure{
	{429, "", answerThrottled},
	{503, "", answerThrottled},
	{408, "", answerTimeout},
	{504, "", answerTimeout},
	{409, "", answerFailed},
	{424, "", answerFailed},
	{500, "", answerFailed},
	{502, "", answerFailed},
	{0, "", answerFailed},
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
	return failureHandlerWith(t, provider, call, url, attempts, nil)
}

// failureHandlerWith is failureHandler with a change to the configuration.
func failureHandlerWith(t *testing.T, provider, call, url string, attempts int, configure func(*config.Config)) http.HandlerFunc {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", url)
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	cfg := failureConfig(provider, url, attempts)
	if configure != nil {
		configure(cfg)
	}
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
	require.GreaterOrEqual(t, len(events), 2)
	require.Equal(t, "context", events[0].name)
	last := events[len(events)-1]
	require.Equal(t, "error", last.name)
	data, err := json.Marshal(last.data)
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

// TestQueryForwardsProviderWait checks the Retry-After of a throttled query against
// the wait that an OpenAI-compatible provider asked for. A streamed query has sent
// its headers when synthesis is refused, so only the error event reports it.
func TestQueryForwardsProviderWait(t *testing.T) {
	date := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(http.TimeFormat) }
	tests := []struct {
		name   string
		header func() string
		want   string
	}{
		{"no header", func() string { return "" }, "2"},
		{"zero", func() string { return "0" }, "2"},
		{"one second", func() string { return "1" }, "2"},
		{"negative", func() string { return "-5" }, "2"},
		{"text", func() string { return "soon" }, "2"},
		{"a date in the past", func() string { return date(-45 * time.Second) }, "2"},
		{"thirty seconds", func() string { return "30" }, "30"},
		{"the upper bound", func() string { return "120" }, "120"},
		{"above the bound", func() string { return "121" }, "120"},
		{"a day", func() string { return "86400" }, "120"},
		{"above 64 bits", func() string { return "99999999999999999999" }, "120"},
	}
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, call := range []string{"embedding", "synthesis"} {
			for _, stream := range []bool{false, true} {
				for _, tc := range tests {
					t.Run(fmt.Sprintf("%d/%s/stream=%t/%s", status, call, stream, tc.name), func(t *testing.T) {
						var requests atomic.Int32
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							requests.Add(1)
							if header := tc.header(); header != "" {
								w.Header().Set("Retry-After", header)
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(status)
							_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, privateProviderDetail)
						}))
						t.Cleanup(server.Close)
						h := failureHandler(t, "openai", call, server.URL, 1)
						rec, logs := rejectedQuery(t, h, stream, false)
						eventStream := stream && call == "synthesis"
						retry := rec.Header().Get("Retry-After")
						if !eventStream {
							require.Equal(t, tc.want, retry)
						}
						requireProviderAnswer(t, rec, providerAnswer{http.StatusServiceUnavailable, retry, throttledBody}, eventStream)
						require.EqualValues(t, 1, requests.Load(), "one provider request")
						require.Equal(t, "upstream_throttled", loggedAPIError(t, logs))
					})
				}
			}
		}
	}
}

// TestQueryForwardsProviderDate bounds the answer by the time that was left when the
// provider sent the date and when the answer was complete.
func TestQueryForwardsProviderDate(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, tc := range []struct {
			call   string
			stream bool
		}{{"embedding", false}, {"embedding", true}, {"synthesis", false}} {
			t.Run(fmt.Sprintf("%d/%s/stream=%t", status, tc.call, tc.stream), func(t *testing.T) {
				sent := make(chan time.Time, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					now := time.Now()
					sent <- now
					w.Header().Set("Retry-After", now.Add(45*time.Second).UTC().Format(http.TimeFormat))
					w.WriteHeader(status)
				}))
				t.Cleanup(server.Close)
				rec, _ := rejectedQuery(t, failureHandler(t, "openai", tc.call, server.URL, 1), tc.stream, false)
				answered := time.Now()
				asked := <-sent
				until := asked.Add(45 * time.Second).Truncate(time.Second)
				seconds := func(left time.Duration) int { return int((left + time.Second - 1) / time.Second) }
				got, err := strconv.Atoi(rec.Header().Get("Retry-After"))
				require.NoError(t, err)
				require.LessOrEqual(t, got, seconds(until.Sub(asked)))
				require.GreaterOrEqual(t, got, seconds(until.Sub(answered)))
			})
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
		{"modelStreamErrorException", answerFailed},
		{"internalServerException", answerFailed},
		{"cut", answerFailed},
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
		{"failure mark alone", domain.ModelFailed(errors.New("llm: incomplete response stream")), answerFailed, false},
		{"failure mark with a 503", fmt.Errorf("embedder: %w", domain.ModelFailed(unavailable)), answerThrottled, false},
		{"failure mark with a 408", fmt.Errorf("llm: %w", domain.ModelFailed(timedOut)), answerTimeout, false},
		{"failure mark with throttling", domain.ModelFailed(domain.ErrUpstreamThrottled), answerThrottled, false},
		{"failure mark with a timeout", domain.ModelFailed(domain.ErrUpstreamTimeout), answerTimeout, false},
		{"failure mark with a cancellation", domain.ModelFailed(context.Canceled), providerAnswer{}, true},
		{"failure mark with a deadline", domain.ModelFailed(context.DeadlineExceeded), answerTimeout, false},
		{"failure mark with a failed count", fmt.Errorf("%w: %w", pipeline.ErrSynthesisCountFailed, domain.ModelFailed(errors.New("count"))), providerAnswer{http.StatusBadGateway, "", `{"error":"synthesis","message":"synthesis input counting failed"}`}, false},
		{"unmarked error from an AWS response", awsResponseError(0, errors.New("connection refused")), answerPipeline, false},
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
		{"credential mark with a 503", fmt.Errorf("get identity: %w", domain.CredentialsUnavailable(unavailable)), answerPipeline, false},
		{"credential mark with a 429", domain.CredentialsUnavailable(awsResponseError(http.StatusTooManyRequests, errors.New("operation error"))), answerPipeline, false},
		{"credential mark with a 408", domain.CredentialsUnavailable(timedOut), answerPipeline, false},
		{"credential mark with a 504", domain.CredentialsUnavailable(awsResponseError(http.StatusGatewayTimeout, errors.New("operation error"))), answerPipeline, false},
		{"credential mark with a throttling code", domain.CredentialsUnavailable(&smithy.GenericAPIError{Code: "ThrottlingException"}), answerPipeline, false},
		{"credential mark with a failed count", fmt.Errorf("%w: %w", pipeline.ErrSynthesisCountFailed, domain.CredentialsUnavailable(unavailable)), answerPipeline, false},
		{"credential mark with a cancellation", domain.CredentialsUnavailable(&aws.RequestCanceledError{Err: context.Canceled}), providerAnswer{}, true},
		{"credential mark with a deadline", domain.CredentialsUnavailable(&aws.RequestCanceledError{Err: context.DeadlineExceeded}), answerTimeout, false},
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

// unusableAnswer is a provider answer that is no refusal and no known failure.
type unusableAnswer struct {
	name, provider, call string
	stream               bool
	// serve is nil for a provider that does not accept connections.
	serve func(http.ResponseWriter)
	// events are the event names of a streamed answer that reached its first event.
	events []string
	// maxOutput is SYNTHESIS_MAX_OUTPUT_TOKENS, when the case changes it.
	maxOutput int
	// deltaBytes is the size of the text that a streamed answer sent before it failed.
	deltaBytes int
	want       providerAnswer
	// noCredentials removes the AWS credentials, so that nothing is sent.
	noCredentials bool
	requests      int
	// logged is a part of the error text in the failure log. The text of the
	// provider is in neither the log nor the answer.
	logged string
}

func TestQueryUnusableProviderAnswer(t *testing.T) {
	jsonBody := func(body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}
	}
	eventStream := func(body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, body)
		}
	}
	bodyCut := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "500")
		_, _ = io.WriteString(w, `{"cho`)
	}
	redirect := func(w http.ResponseWriter) {
		w.Header().Set("Location", "/moved")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	delta := `data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n"
	withDelta := []string{"context", "delta", "error"}
	// A server that ignores the output limit streams 512 KiB deltas. The client
	// forwards eight of them, which is the whole bound of 4 MiB, and fails on the ninth.
	oversizedDelta := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("a", 512<<10) + `"}}]}` + "\n\n"
	oversizedAnswer := []string{"context"}
	for range 8 {
		oversizedAnswer = append(oversizedAnswer, "delta")
	}
	oversizedAnswer = append(oversizedAnswer, "error")
	withoutDelta := []string{"context", "error"}
	for _, tc := range []unusableAnswer{
		{name: "redirect", provider: "openai", call: "synthesis", serve: redirect, want: answerFailed, requests: 1},
		{name: "HTML", provider: "openai", call: "synthesis", serve: jsonBody("<html>"), want: answerFailed, requests: 1},
		{name: "error object", provider: "openai", call: "synthesis", serve: jsonBody(`{"error":{"message":"private provider detail"}}`), want: answerFailed, requests: 1, logged: "error object in completion response"},
		{name: "rate limit in an error object", provider: "openai", call: "synthesis", serve: jsonBody(`{"error":{"message":"private provider detail","type":"rate_limit_error","code":"rate_limit_exceeded"}}`), want: answerThrottled, requests: 1, logged: "error object in completion response"},
		{name: "overload in an error object", provider: "openai", call: "synthesis", serve: jsonBody(`{"error":{"message":"private provider detail","type":"service_unavailable_error","code":"server_is_overloaded"}}`), want: answerThrottled, requests: 1},
		{name: "exhausted credit in an error object", provider: "openai", call: "synthesis", serve: jsonBody(`{"error":{"message":"private provider detail","code":"credit_balance_exhausted"}}`), want: answerFailed, requests: 1},
		{name: "refusal without text", provider: "openai", call: "synthesis", serve: jsonBody(`{"choices":[{"index":0,"message":{"content":null,"refusal":"private provider detail"},"finish_reason":"stop"}]}`), want: answerNoText, requests: 1, logged: "synthesis returned no text: the model refused to answer"},
		{name: "content filter without text", provider: "openai", call: "synthesis", serve: jsonBody(`{"choices":[{"index":0,"message":{"content":null},"finish_reason":"content_filter"}]}`), want: answerNoText, requests: 1, logged: "synthesis returned no text: the provider filtered the answer"},
		{name: "refusal without text", provider: "openai", call: "synthesis", stream: true, serve: eventStream(`data: {"choices":[{"index":0,"delta":{"refusal":"private provider detail"}}]}` + "\n\n" + `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"), events: []string{"context", "error"}, want: answerNoText, requests: 1, logged: "synthesis returned no text: the model refused to answer"},
		{name: "content filter without text", provider: "openai", call: "synthesis", stream: true, serve: eventStream(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}` + "\n\ndata: [DONE]\n\n"), events: []string{"context", "error"}, want: answerNoText, requests: 1, logged: "synthesis returned no text: the provider filtered the answer"},
		{name: "limit inside inline reasoning", provider: "openai", call: "synthesis", serve: jsonBody(`{"choices":[{"index":0,"message":{"content":"<think>private provider detail"},"finish_reason":"length"}]}`), maxOutput: 2048, want: answerNoText, requests: 1, logged: "synthesis returned no text: the model stopped at the limit of 2048 output tokens"},
		{name: "limit inside inline reasoning", provider: "openai", call: "synthesis", stream: true, serve: eventStream(`data: {"choices":[{"index":0,"delta":{"content":"<think>private provider detail"}}]}` + "\n\n" + `data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n"), events: withoutDelta, maxOutput: 2048, want: answerNoText, requests: 1, logged: "synthesis returned no text: the model stopped at the limit of 2048 output tokens"},
		{name: "body cut", provider: "openai", call: "synthesis", serve: bodyCut, want: answerFailed, requests: 1},
		{name: "no event stream", provider: "openai", call: "synthesis", stream: true, serve: jsonBody(`{}`), events: withoutDelta, want: answerFailed, requests: 1},
		{name: "stream error event", provider: "openai", call: "synthesis", stream: true, serve: eventStream(delta + `data: {"error":{"message":"private provider detail"}}` + "\n\n"), events: withDelta, want: answerFailed, requests: 1, logged: "upstream stream error"},
		{name: "stream rate limit event", provider: "openai", call: "synthesis", stream: true, serve: eventStream(delta + `data: {"error":{"message":"private provider detail","type":"rate_limit_exceeded"}}` + "\n\n"), events: withDelta, want: answerThrottled, requests: 1, logged: "upstream stream error"},
		{name: "stream overload event", provider: "openai", call: "synthesis", stream: true, serve: eventStream(delta + `data: {"error":{"message":"private provider detail","code":"server_is_overloaded"}}` + "\n\n"), events: withDelta, want: answerThrottled, requests: 1},
		{name: "stream ends early", provider: "openai", call: "synthesis", stream: true, serve: eventStream(delta), events: withDelta, want: answerFailed, requests: 1},
		{name: "stream invalid event", provider: "openai", call: "synthesis", stream: true, serve: eventStream("data: {\n\n"), events: withoutDelta, want: answerFailed, requests: 1},
		{name: "stream answer above the size bound", provider: "openai", call: "synthesis", stream: true, serve: eventStream(strings.Repeat(oversizedDelta, 10)), events: oversizedAnswer, maxOutput: 25_000, deltaBytes: 4 << 20, want: answerFailed, requests: 1},
		{name: "HTML", provider: "openai", call: "embedding", serve: jsonBody("<html>"), want: answerFailed, requests: 1},
		{name: "body cut", provider: "openai", call: "embedding", serve: bodyCut, want: answerFailed, requests: 1},
		{name: "HTML", provider: "bedrock", call: "synthesis", serve: jsonBody("<html>"), want: answerFailed, requests: 1},
		{name: "HTML", provider: "bedrock", call: "embedding", serve: jsonBody("<html>"), want: answerFailed, requests: 1},
		{name: "refused connection", provider: "openai", call: "synthesis", want: answerFailed, logged: "openai: HTTP request failed: connection refused"},
		{name: "refused connection", provider: "openai", call: "embedding", want: answerFailed, logged: "openai: HTTP request failed: connection refused"},
		{name: "refused connection", provider: "bedrock", call: "synthesis", want: answerFailed},
		{name: "refused connection", provider: "bedrock", call: "embedding", want: answerFailed},
		// The provider answered with no usable embedding.
		{name: "error object", provider: "openai", call: "embedding", serve: jsonBody(`{"error":{"message":"private provider detail"}}`), want: answerFailed, requests: 1},
		{name: "empty object", provider: "openai", call: "embedding", serve: jsonBody(`{}`), want: answerFailed, requests: 1},
		{name: "no items", provider: "openai", call: "embedding", serve: jsonBody(`{"data":[]}`), want: answerFailed, requests: 1},
		{name: "empty vector", provider: "openai", call: "embedding", serve: jsonBody(`{"data":[{"index":0,"embedding":[]}]}`), want: answerFailed, requests: 1},
		{name: "two items", provider: "openai", call: "embedding", serve: jsonBody(`{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]},{"index":1,"embedding":[1,0,0,0,0,0,0,0]}]}`), want: answerFailed, requests: 1},
		{name: "wrong index", provider: "openai", call: "embedding", serve: jsonBody(`{"data":[{"index":1,"embedding":[1,0,0,0,0,0,0,0]}]}`), want: answerFailed, requests: 1},
		{name: "null value", provider: "openai", call: "embedding", serve: jsonBody(`{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,null]}]}`), want: answerFailed, requests: 1},
		{name: "error object", provider: "openai", call: "embedding", stream: true, serve: jsonBody(`{"error":{"message":"private provider detail"}}`), want: answerFailed, requests: 1},
		{name: "message", provider: "bedrock", call: "embedding", serve: jsonBody(`{"message":"private provider detail"}`), want: answerFailed, requests: 1},
		{name: "empty object", provider: "bedrock", call: "embedding", serve: jsonBody(`{}`), want: answerFailed, requests: 1},
		{name: "empty vector", provider: "bedrock", call: "embedding", serve: jsonBody(`{"embedding":[]}`), want: answerFailed, requests: 1},
		{name: "message", provider: "bedrock", call: "embedding", stream: true, serve: jsonBody(`{"message":"private provider detail"}`), want: answerFailed, requests: 1},
		// The provider answered, but its model does not match EMBEDDING_DIMENSIONS.
		{name: "wrong dimensions", provider: "openai", call: "embedding", serve: jsonBody(`{"data":[{"index":0,"embedding":[1,0]}]}`), want: answerPipeline, requests: 1, logged: "got 2 dimensions, want 8"},
		{name: "wrong dimensions", provider: "bedrock", call: "embedding", serve: jsonBody(`{"embedding":[1,0]}`), want: answerPipeline, requests: 1, logged: "got 2 dimensions, want 8"},
		// Nothing is sent without credentials.
		{name: "no credentials", provider: "bedrock", call: "embedding", serve: jsonBody(`{}`), want: answerPipeline, noCredentials: true},
		{name: "no credentials", provider: "bedrock", call: "synthesis", serve: jsonBody(`{}`), want: answerPipeline, noCredentials: true},
	} {
		t.Run(fmt.Sprintf("%s/%s/%s", tc.provider, tc.call, tc.name), func(t *testing.T) {
			endpoint := &rejectionEndpoint{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				endpoint.record(r)
				tc.serve(w)
			}))
			t.Cleanup(server.Close)
			if tc.serve == nil {
				server.Close()
			}
			if tc.noCredentials {
				for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
					t.Setenv(name, "")
				}
				t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			}
			h := failureHandlerWith(t, tc.provider, tc.call, server.URL, 1, func(cfg *config.Config) {
				if tc.maxOutput != 0 {
					cfg.SynthesisMaxOutputTokens = tc.maxOutput
				}
				if tc.noCredentials {
					cfg.AWSAccessKeyID, cfg.AWSSecretKey = "", ""
				}
			})
			rec, logs := rejectedQuery(t, h, tc.stream, false)
			// A failed embedding answers before any event, streamed or not.
			streamed := tc.stream && tc.call == "synthesis"
			requireProviderAnswer(t, rec, tc.want, streamed)
			if streamed {
				var names []string
				var sent int
				for _, event := range recordedEvents(t, rec.Body.String()) {
					names = append(names, event.name)
					if event.name == "delta" {
						var text string
						require.NoError(t, json.Unmarshal(event.data["text"], &text))
						sent += len(text)
					}
				}
				require.Equal(t, tc.events, names)
				if tc.deltaBytes != 0 {
					require.Equal(t, tc.deltaBytes, sent)
				}
			}
			require.Len(t, endpoint.requests(), tc.requests)
			require.Equal(t, wantedCode(t, tc.want), loggedAPIError(t, logs))
			require.NotContains(t, logs, privateProviderDetail)
			if tc.logged != "" {
				require.Contains(t, loggedErrorText(t, logs), tc.logged)
			}
			// The address of an OpenAI-compatible server reaches no log line. The error of the
			// Bedrock SDK carries its endpoint, which is a public service address.
			if tc.provider == "openai" {
				require.NotContains(t, logs, strings.TrimPrefix(server.URL, "http://"))
			}
		})
	}
}

// awsCredentialFailure is one answer of a credential service while the service has
// no static AWS keys. A status of 0 is a service that is not reachable, and a
// source of "disabled" is a chain with no credential service at all.
type awsCredentialFailure struct {
	source string
	status int
	code   string
	// logged is part of the failure log's error text, from the credential
	// service's answer. A container credential endpoint's text has no status.
	logged string
}

func (f awsCredentialFailure) String() string {
	return fmt.Sprintf("%s/%d/%s", f.source, f.status, f.code)
}

var awsCredentialFailures = []awsCredentialFailure{
	{"metadata", 403, "", "StatusCode: 403"},
	{"metadata", 404, "", "StatusCode: 404"},
	{"metadata", 500, "", "StatusCode: 500"},
	{"metadata", 503, "", "StatusCode: 503"},
	{"metadata", 429, "", "StatusCode: 429"},
	{"metadata", 504, "", "StatusCode: 504"},
	{"metadata", 200, "AssumeRoleUnauthorizedAccess", "AssumeRoleUnauthorizedAccess"},
	{"metadata", 0, "", "ec2imds"},
	{"disabled", 0, "", "EC2 IMDS"},
	{"container", 403, "", "failed to load credentials"},
	{"container", 404, "", "failed to load credentials"},
	{"container", 500, "", "failed to load credentials"},
	{"container", 503, "", "failed to load credentials"},
	{"container", 429, "ThrottlingException", "ThrottlingException"},
	{"container", 403, "AccessDeniedException", "AccessDeniedException"},
	{"sts", 400, "InvalidIdentityToken", "StatusCode: 400"},
	{"sts", 403, "AccessDenied", "StatusCode: 403"},
	{"sts", 400, "Throttling", "StatusCode: 400"},
	{"sts", 500, "InternalFailure", "StatusCode: 500"},
	{"sts", 503, "ServiceUnavailable", "StatusCode: 503"},
}

// loggedErrorText returns the error attribute of the failure log.
func loggedErrorText(t *testing.T, logs string) string {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == "query processing failed" {
			return fmt.Sprint(entry["error"])
		}
	}
	t.Fatalf("no failure log: %s", logs)
	return ""
}

// AWS credentials that cannot be obtained answer as a pipeline failure, whatever
// the credential service answered, because no request reaches the model provider.
func TestQueryCredentialFailures(t *testing.T) {
	for _, call := range []string{"synthesis", "embedding", "embedding+profile"} {
		for _, failure := range awsCredentialFailures {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", call, failure, stream), func(t *testing.T) {
					credentials := credentialService(t, failure)
					bedrock := &rejectionEndpoint{}
					model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						bedrock.record(r)
						w.WriteHeader(http.StatusInternalServerError)
					}))
					t.Cleanup(model.Close)
					credentials.closeAfter(t, model)
					h := failureHandlerWith(t, "bedrock", call, model.URL, 1, func(cfg *config.Config) {
						cfg.AWSAccessKeyID, cfg.AWSSecretKey = "", ""
					})
					rec, logs := rejectedQuery(t, h, stream, false)
					requireProviderAnswer(t, rec, answerPipeline, stream && call == "synthesis")
					require.Empty(t, bedrock.requests(), "no request reaches the model provider")
					require.Equal(t, "pipeline", loggedAPIError(t, logs))
					logged := loggedErrorText(t, logs)
					require.Contains(t, logged, failure.logged)
					require.NotContains(t, logged, domain.ErrEmbeddingDenied.Error())
					require.NotContains(t, logged, domain.ErrModelRejected.Error())
					if failure.status != 0 {
						require.NotZero(t, credentials.requests.Load(), "the credential service was asked")
					}
					if credentials.unreachable {
						require.Zero(t, credentials.requests.Load(), "the closed metadata service gets no request")
					}
				})
			}
		}
	}
}
