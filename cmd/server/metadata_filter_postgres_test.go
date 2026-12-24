package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// countingProvider answers embeddings and chat requests, also as a stream, and
// counts the embeddings requests.
func countingProvider(t *testing.T) (address string, embeddings *atomic.Int64) {
	t.Helper()
	embeddings = new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case r.URL.Path == "/embeddings":
			embeddings.Add(1)
			_, _ = fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		case request.Stream:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"synthetic"}}]}`+"\n\n"+
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		default:
			_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"synthetic"},"finish_reason":"stop"}]}`)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, embeddings
}

// The handler tests use a store of their own. Only the server shows that the store
// it assembles still applies the conditions.
func TestServerWithPostgresVectorsFiltersByMetadata(t *testing.T) {
	provider, embeddings := countingProvider(t)
	addr, stop := startOfflineServer(t, map[string]string{
		"GO_RAG_FAKE_MODE": "false", "VECTOR_STORE": "postgres", "EMBEDDING_DIMENSIONS": "2", "OPENAI_BASE_URL": provider,
		"EMBEDDING_PROVIDER": "openai", "OPENAI_EMBEDDING_MODEL": "embed", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat",
	})
	send := func(method, path, accept, body string) (status int, answer string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, bytes.NewBufferString(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", accept)
		resp, err := (&http.Client{Transport: withServiceToken{}}).Do(req)
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(data)
	}
	const jsonType, streamType = "application/json", "text/event-stream"
	ids := map[string]string{}
	for _, year := range []string{"2023", "2024"} {
		status, answer := send(http.MethodPost, "/ingest", jsonType, `{"content":"Notice periods of `+year+`.","metadata":{"year":`+year+`}}`)
		require.Equal(t, http.StatusAccepted, status, answer)
		var accepted struct {
			DocumentID string `json:"document_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(answer), &accepted))
		ids[year] = accepted.DocumentID
		require.Eventually(t, func() bool {
			_, answer = send(http.MethodGet, "/documents/"+accepted.DocumentID, jsonType, "")
			return strings.Contains(answer, `"status":"completed"`)
		}, 20*time.Second, 50*time.Millisecond)
	}
	query := func(accept, year string) (status int, answer string) {
		t.Helper()
		return send(http.MethodPost, "/query", accept, `{"query":"Which notice periods apply?","filter_metadata":[{"key":"year","op":"gte","value":`+year+`}]}`)
	}

	before := embeddings.Load()
	status, answer := send(http.MethodPost, "/documents/search", jsonType, `{"filter_metadata":[{"key":"year","op":"gte","value":2024},{"key":"title","op":"eq","value":"x"}]}`)
	require.Equal(t, http.StatusOK, status, answer)
	require.JSONEq(t, `{"documents":[],"count":0,"total":0,"not_completed":0,"missing":[{"key":"year","documents":0},{"key":"title","documents":2}],"next_after":null}`, answer)
	status, answer = send(http.MethodPost, "/documents/search", jsonType, `{"filter_metadata":[{"key":"year","op":"gte","value":2024}]}`)
	require.Equal(t, http.StatusOK, status, answer)
	require.Contains(t, answer, `"count":1,"total":1,"not_completed":0`)
	require.Contains(t, answer, ids["2024"])
	require.NotContains(t, answer, ids["2023"])
	require.Equal(t, before, embeddings.Load(), "finding documents needs no model")

	for _, accept := range []string{jsonType, streamType} {
		status, answer := query(accept, "2024")
		require.Equal(t, http.StatusOK, status, answer)
		require.Contains(t, answer, `"filter_matched":true`)
		require.Contains(t, answer, ids["2024"])
		require.NotContains(t, answer, ids["2023"])
		require.Contains(t, answer, "synthetic")

		before := embeddings.Load()
		status, answer = query(accept, "2025")
		require.Equal(t, http.StatusOK, status, answer)
		require.Contains(t, answer, `"filter_matched":false`)
		require.Contains(t, answer, `"finish_reason":"no_evidence"`)
		require.Equal(t, before, embeddings.Load(), "nothing is embedded when nothing matches")

		status, answer = query(accept, "null")
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, answer, "filter_metadata[0].value must be a string of at most 1024 bytes or a number")
	}
	require.NoError(t, stop())
}
