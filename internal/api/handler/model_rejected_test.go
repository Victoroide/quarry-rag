package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/stretchr/testify/require"
)

const (
	modelRejectedBody    = `{"error":"model_rejected","message":"model provider rejected the synthesis request"}`
	rejectedProviderArn  = "arn:aws:bedrock:us-east-1:123456789012:inference-profile/private-profile"
	rejectedProviderText = "The provided model identifier is invalid for " + rejectedProviderArn
)

type rejectionEndpoint struct {
	mu    sync.Mutex
	paths []string
}

func (e *rejectionEndpoint) record(r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paths = append(e.paths, r.URL.Path)
}

func (e *rejectionEndpoint) requests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.paths...)
}

func rejectionConfig() *config.Config {
	return &config.Config{
		MaxChunksPerQuery: 10, AWSRegion: "us-east-1", AWSAccessKeyID: "test-key", AWSSecretKey: "test-secret", AWSMaxAttempts: 2,
		BedrockPrimaryModel: "primary-model", BedrockFallbackModel: "fallback-model", SynthesisModel: "primary",
		QueryTimeout: time.Minute, SynthesisTimeout: 30 * time.Second,
	}
}

func bedrockRejectionHandler(t *testing.T, cfg *config.Config, serve http.HandlerFunc) (http.HandlerFunc, *rejectionEndpoint) {
	t.Helper()
	endpoint := &rejectionEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint.record(r)
		serve(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", server.URL)
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	client, err := llm.NewClient(t.Context(), cfg)
	require.NoError(t, err)
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(client)
	return rejectionQueryHandler(cfg, amb), endpoint
}

func openAIRejectionHandler(t *testing.T, status int) (http.HandlerFunc, *rejectionEndpoint) {
	t.Helper()
	endpoint := &rejectionEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, `{"error":{"message":"private provider detail","type":"invalid_request_error"}}`)
	}))
	t.Cleanup(server.Close)
	cfg := &config.Config{LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", MaxChunksPerQuery: 10, QueryTimeout: time.Minute, SynthesisTimeout: 30 * time.Second}
	client, err := llm.NewOpenAIClient(cfg)
	require.NoError(t, err)
	amb := llm.NewAmbassador(cfg)
	amb.SetGenerator(client)
	return rejectionQueryHandler(cfg, amb), endpoint
}

func rejectionQueryHandler(cfg *config.Config, amb *llm.Ambassador) http.HandlerFunc {
	chunks := []domain.ScoredChunk{{Chunk: domain.Chunk{ID: "chunk", DocumentID: "document", Index: 4, Text: "Archive evidence"}, Score: .9}}
	return QueryHandler(retriever.NewRetriever(citationQueryStore{chunks: chunks}, embedder.NewFakeEmbedder(8), .7, 10), amb, cfg, nil)
}

func rejectionFrame(t *testing.T, kind, name, payload string) []byte {
	t.Helper()
	var frame bytes.Buffer
	message := eventstream.Message{Payload: []byte(payload)}
	message.Headers.Set(":message-type", eventstream.StringValue(kind))
	if kind == "exception" {
		message.Headers.Set(":exception-type", eventstream.StringValue(name))
	} else {
		message.Headers.Set(":event-type", eventstream.StringValue(name))
	}
	message.Headers.Set(":content-type", eventstream.StringValue("application/json"))
	require.NoError(t, eventstream.NewEncoder().Encode(&frame, message))
	return frame.Bytes()
}

func bedrockStatusError(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Errortype", code)
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"message":%q}`, rejectedProviderText)
	}
}

func bedrockValidationEvent(t *testing.T, afterText bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		if afterText {
			_, _ = w.Write(rejectionFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"partial"}}`))
		}
		_, _ = w.Write(rejectionFrame(t, "exception", "validationException", fmt.Sprintf(`{"message":%q}`, rejectedProviderText)))
	}
}

// rejectedQuery runs one query and returns the recorder and the log it wrote.
func rejectedQuery(t *testing.T, h http.HandlerFunc, stream, redact bool) (rec *httptest.ResponseRecorder, logText string) {
	t.Helper()
	logs := captureLeveledLogs(t)
	ctx := tracing.WithRedactIdentifiers(t.Context(), redact)
	r := streamQueryRequest(ctx, `{"query":"archive","mode":"global"}`)
	if !stream {
		r.Header.Del("Accept")
	}
	rec = httptest.NewRecorder()
	h(rec, r)
	return rec, logs.String()
}

func requireModelRejectedAnswer(t *testing.T, rec *httptest.ResponseRecorder, stream, afterText bool) {
	t.Helper()
	if !stream {
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Empty(t, rec.Header().Get("Retry-After"))
		require.JSONEq(t, modelRejectedBody, rec.Body.String())
		return
	}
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
	require.JSONEq(t, modelRejectedBody, string(data))
	require.Empty(t, rec.Header().Get("Retry-After"))
}

func TestQueryModelRejected(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterText  bool
		streamOnly bool
		// serve builds the handler under test; it returns the log text that
		// the provider failure must carry once.
		serve  func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint)
		logged string
	}{
		{"bedrock 400 validation", false, false, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return bedrockRejectionHandler(t, rejectionConfig(), bedrockStatusError(400, "ValidationException"))
		}, rejectedProviderText},
		{"bedrock 403 access denied", false, false, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return bedrockRejectionHandler(t, rejectionConfig(), bedrockStatusError(403, "AccessDeniedException"))
		}, rejectedProviderText},
		{"bedrock 404 unknown model", false, false, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return bedrockRejectionHandler(t, rejectionConfig(), bedrockStatusError(404, "ResourceNotFoundException"))
		}, rejectedProviderText},
		{"bedrock validation event before text", false, true, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return bedrockRejectionHandler(t, rejectionConfig(), bedrockValidationEvent(t, false))
		}, rejectedProviderText},
		{"bedrock validation event after text", true, true, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return bedrockRejectionHandler(t, rejectionConfig(), bedrockValidationEvent(t, true))
		}, rejectedProviderText},
		{"openai 400", false, false, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return openAIRejectionHandler(t, http.StatusBadRequest)
		}, "model provider rejected the request: openai: HTTP status 400"},
		{"openai 422", false, false, func(t *testing.T) (http.HandlerFunc, *rejectionEndpoint) {
			return openAIRejectionHandler(t, http.StatusUnprocessableEntity)
		}, "model provider rejected the request: openai: HTTP status 422"},
	} {
		for _, stream := range []bool{false, true} {
			if tc.streamOnly && !stream {
				// A synchronous Bedrock call has no event stream.
				continue
			}
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				h, endpoint := tc.serve(t)
				rec, logs := rejectedQuery(t, h, stream, false)
				requireModelRejectedAnswer(t, rec, stream, tc.afterText && stream)
				for _, private := range []string{rejectedProviderArn, "private provider detail", "invalid for", "primary-model", "fallback-model", "chat"} {
					require.NotContains(t, rec.Body.String(), private)
				}
				require.Len(t, endpoint.requests(), 1, "a refused request must reach the provider once")
				require.Equal(t, 1, strings.Count(logs, `"msg":"query processing failed"`))
				require.Equal(t, 1, strings.Count(logs, tc.logged))
				require.Contains(t, logs, `"api_error":"model_rejected"`)

				redactedHandler, _ := tc.serve(t)
				redacted, redactedLogs := rejectedQuery(t, redactedHandler, stream, true)
				requireModelRejectedAnswer(t, redacted, stream, tc.afterText && stream)
				require.Contains(t, redactedLogs, `"api_error":"model_rejected"`)
				require.Contains(t, redactedLogs, "operation failed")
				require.NotContains(t, redactedLogs, "invalid for")
				require.NotContains(t, redactedLogs, rejectedProviderArn)
			})
		}
	}
}

func TestModelRejectedDoesNotTryTheOtherModel(t *testing.T) {
	for _, route := range []struct{ setting, model string }{{"primary", "primary-model"}, {"fallback", "fallback-model"}} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", route.setting, stream), func(t *testing.T) {
				cfg := rejectionConfig()
				cfg.SynthesisModel = route.setting
				h, endpoint := bedrockRejectionHandler(t, cfg, bedrockStatusError(400, "ValidationException"))
				rec, _ := rejectedQuery(t, h, stream, false)
				requireModelRejectedAnswer(t, rec, stream, false)
				paths := endpoint.requests()
				require.Len(t, paths, 1)
				require.Contains(t, paths[0], "/model/"+route.model+"/")
			})
		}
	}
}

func TestModelRejectedAnswerPrecedence(t *testing.T) {
	code, retry, body := queryErrorResponse(fmt.Errorf("llm: converse: %w", domain.ErrModelRejected))
	require.Equal(t, http.StatusBadGateway, code)
	require.Empty(t, retry)
	require.Equal(t, APIError{Error: "model_rejected", Message: "model provider rejected the synthesis request"}, body)

	code, retry, body = queryErrorResponse(fmt.Errorf("%w: %w", domain.ErrModelRejected, domain.ErrUpstreamThrottled))
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, "2", retry)
	require.Equal(t, "upstream_throttled", body.Error)

	code, _, body = queryErrorResponse(fmt.Errorf("%w: %w", domain.ErrModelRejected, context.DeadlineExceeded))
	require.Equal(t, http.StatusGatewayTimeout, code)
	require.Equal(t, "timeout", body.Error)

	code, _, _ = queryErrorResponse(fmt.Errorf("%w: %w", domain.ErrModelRejected, context.Canceled))
	require.Zero(t, code)
}

type auditCounter struct {
	mu     sync.Mutex
	events []domain.SecurityAuditEvent
}

func (a *auditCounter) RecordSecurityAudit(_ context.Context, event domain.SecurityAuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, event)
	return nil
}

func TestModelRejectedMetricsAndAudit(t *testing.T) {
	service := metrics.NewService(nil)
	h, _ := bedrockRejectionHandler(t, rejectionConfig(), bedrockStatusError(400, "ValidationException"))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /query", h)
	chain := middleware.Metrics(mux, service)
	for _, stream := range []bool{false, true} {
		r := streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`)
		if !stream {
			r.Header.Del("Accept")
		}
		chain.ServeHTTP(httptest.NewRecorder(), r)
	}
	var exposition strings.Builder
	require.NoError(t, service.Registry.WriteText(&exposition))
	require.Contains(t, exposition.String(), `quarry_http_requests_total{route="POST /query",code="502"} 1`+"\n")
	require.Contains(t, exposition.String(), `quarry_http_requests_total{route="POST /query",code="200"} 1`+"\n")
	require.NotContains(t, exposition.String(), `code="500"`)

	recorder := &auditCounter{}
	recordQueryPostAdmissionAudit(t.Context(), recorder, &middleware.VerifiedSubject{}, nil, fmt.Errorf("llm: %w", domain.ErrModelRejected))
	require.Empty(t, recorder.events)
}

func TestQueryFailureLogsTheAnswerCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"internal", errors.New("private detail"), "pipeline"},
		{"timeout", context.DeadlineExceeded, "timeout"},
		{"throttled", domain.ErrUpstreamThrottled, "upstream_throttled"},
		{"rejected", domain.ErrModelRejected, "model_rejected"},
		{"canceled", context.Canceled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			rec := httptest.NewRecorder()
			writeQueryError(rec, streamQueryRequest(t.Context(), `{}`), tc.err)
			var entry map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry))
			require.Equal(t, "query processing failed", entry["msg"])
			require.Equal(t, tc.code, entry["api_error"])
			require.Contains(t, entry, "error")
		})
	}
}

func TestStreamedQueryFailureLogsTheAnswerCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"internal", errors.New("private detail"), "pipeline"},
		{"rejected", fmt.Errorf("llm: %w", domain.ErrModelRejected), "model_rejected"},
		{"canceled", context.Canceled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			rec := httptest.NewRecorder()
			c := &queryStreamConverser{call: func(_ context.Context, fn func(string) error) (*bedrockruntime.ConverseOutput, error) {
				if err := fn("partial"); err != nil {
					return nil, err
				}
				return nil, tc.err
			}}
			streamQueryHandler(streamQueryConfig(), true, c)(rec, streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`))
			var entry map[string]any
			for _, line := range strings.Split(logs.String(), "\n") {
				var candidate map[string]any
				if json.Unmarshal([]byte(line), &candidate) == nil && candidate["msg"] == "query processing failed" {
					entry = candidate
				}
			}
			require.NotNil(t, entry, logs.String())
			require.Equal(t, tc.code, entry["api_error"])
			events := recordedEvents(t, rec.Body.String())
			if tc.code == "" {
				for _, event := range events {
					require.NotEqual(t, "error", event.name)
				}
				return
			}
			last := events[len(events)-1]
			require.Equal(t, "error", last.name)
			require.JSONEq(t, `"`+tc.code+`"`, string(last.data["error"]))
		})
	}
}
