package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

const (
	embeddingRejectedBody = `{"error":"model_rejected","message":"model provider rejected the embedding request"}`
	embeddingLimitBody    = `{"error":"embedding_model_limit","message":"embedding model rejected the input length"}`
)

var (
	answerEmbeddingRejected = providerAnswer{http.StatusBadGateway, "", embeddingRejectedBody}
	answerEmbeddingLimit    = providerAnswer{http.StatusBadGateway, "", embeddingLimitBody}
)

var bedrockEmbeddingRefusals = []providerFailure{
	{400, "ValidationException", answerEmbeddingRejected},
	{401, "UnrecognizedClientException", answerEmbeddingRejected},
	{403, "AccessDeniedException", answerEmbeddingRejected},
	{403, "", answerEmbeddingRejected},
	{404, "ResourceNotFoundException", answerEmbeddingRejected},
}

var openAIEmbeddingRefusals = []providerFailure{
	{400, "", answerEmbeddingRejected},
	{401, "", answerEmbeddingRejected},
	{403, "", answerEmbeddingRejected},
	{404, "", answerEmbeddingRejected},
	{413, "", answerEmbeddingRejected},
	{422, "", answerEmbeddingRejected},
}

// embeddingQuery sends one query body and returns the recorder and the log.
func embeddingQuery(t *testing.T, h http.HandlerFunc, body string, stream bool) (rec *httptest.ResponseRecorder, logText string) {
	t.Helper()
	logs := captureLeveledLogs(t)
	r := streamQueryRequest(tracing.WithRedactIdentifiers(t.Context(), false), body)
	if !stream {
		r.Header.Del("Accept")
	}
	rec = httptest.NewRecorder()
	h(rec, r)
	return rec, logs.String()
}

func requireEmbeddingAnswer(t *testing.T, rec *httptest.ResponseRecorder, want providerAnswer, logs string) {
	t.Helper()
	// The embedding comes before the first event, so a streamed query gets the same plain answer.
	require.Equal(t, want.status, rec.Code, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Empty(t, rec.Header().Get("Retry-After"))
	require.JSONEq(t, want.body, rec.Body.String())
	for _, private := range []string{privateProviderDetail, `"embed"`, "amazon.titan", "primary-model", `"chat"`} {
		require.NotContains(t, rec.Body.String(), private)
	}
	var body APIError
	require.NoError(t, json.Unmarshal([]byte(want.body), &body))
	require.Equal(t, body.Error, loggedAPIError(t, logs))
}

func TestQueryEmbeddingRejected(t *testing.T) {
	for _, provider := range []string{"bedrock", "openai"} {
		refusals := bedrockEmbeddingRefusals
		if provider == "openai" {
			refusals = openAIEmbeddingRefusals
		}
		for _, call := range []string{"embedding", "embedding+profile"} {
			for _, refusal := range refusals {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%t", provider, call, refusal, stream), func(t *testing.T) {
						server, endpoint := failureServer(t, refusal, provider == "openai")
						h := failureHandler(t, provider, call, server.URL, 2)
						rec, logs := embeddingQuery(t, h, `{"query":"archive","mode":"global"}`, stream)
						requireEmbeddingAnswer(t, rec, refusal.want, logs)
						require.Len(t, endpoint.requests(), 1, "one embedding request, and no synthesis request")
					})
				}
			}
		}
	}
}

func TestQueryEmbeddingRejectedInEveryMode(t *testing.T) {
	for _, provider := range []string{"bedrock", "openai"} {
		refusal := providerFailure{403, "AccessDeniedException", answerEmbeddingRejected}
		if provider == "openai" {
			refusal = providerFailure{400, "", answerEmbeddingRejected}
		}
		for _, mode := range []string{"", "auto", "local", "global"} {
			for _, answer := range []string{"generated", "evidence"} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/mode=%s/%s/stream=%t", provider, mode, answer, stream), func(t *testing.T) {
						server, endpoint := failureServer(t, refusal, provider == "openai")
						h := failureHandler(t, provider, "embedding", server.URL, 2)
						body := fmt.Sprintf(`{"query":"archive","mode":%q,"answer_mode":%q}`, mode, answer)
						rec, logs := embeddingQuery(t, h, body, stream)
						requireEmbeddingAnswer(t, rec, refusal.want, logs)
						require.Len(t, endpoint.requests(), 1)
					})
				}
			}
		}
	}
}

func TestEmbeddingWindowKeepsItsCode(t *testing.T) {
	const window = `{"error":{"code":"context_length_exceeded","message":"private provider detail"}}`
	for _, tc := range []struct {
		name, provider, call string
		serve                http.HandlerFunc
		want                 providerAnswer
	}{
		{"openai with a profile", "openai", "embedding+profile", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, window)
		}, answerEmbeddingLimit},
		{"bedrock with a profile", "bedrock", "embedding+profile", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Amzn-Errortype", "ValidationException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"message":"Too many input tokens. Max input tokens: 4"}`)
		}, answerEmbeddingLimit},
		// Without a profile the provider's text is not read, so this is a plain refusal.
		{"openai without a profile", "openai", "embedding", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, window)
		}, answerEmbeddingRejected},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var requests rejectionEndpoint
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.record(r)
					tc.serve(w, r)
				}))
				t.Cleanup(server.Close)
				h := failureHandler(t, tc.provider, tc.call, server.URL, 2)
				rec, logs := embeddingQuery(t, h, `{"query":"archive","mode":"global"}`, stream)
				requireEmbeddingAnswer(t, rec, tc.want, logs)
				require.Len(t, requests.requests(), 1)
			})
		}
	}
}
