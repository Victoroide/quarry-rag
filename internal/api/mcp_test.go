package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/mcphttp"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const (
	mcpToken = "configured-service-token"
	mcpList  = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_list_documents","arguments":{}}}`
)

// slowListStore answers a listing after a delay.
type slowListStore struct {
	domain.ChunkStore
	delay time.Duration
}

func (s slowListStore) ListDocumentsPage(context.Context, string, int) ([]domain.DocumentSummary, error) {
	time.Sleep(s.delay)
	return []domain.DocumentSummary{{ID: "listed-document"}}, nil
}

func (slowListStore) StreamDocuments(context.Context, func(domain.DocumentSummary) error) error {
	return nil
}

func (slowListStore) GetDocumentSummary(context.Context, domain.DocumentID) (*domain.DocumentSummary, error) {
	return nil, domain.ErrDocumentNotFound
}

func newMCPHandler(t *testing.T, deps *RouterDeps) http.Handler {
	t.Helper()
	handler, err := NewMCPHandler(deps, NewRouter(deps), mcphttp.Options{Concurrency: 4, CallTimeout: 5 * time.Second})
	require.NoError(t, err)
	return handler
}

func mcpRequest(ctx context.Context, method, target, body string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-11-25")
	r.Header.Set("X-Service-Token", mcpToken)
	return r
}

func TestMCPHandlerNeedsAServiceToken(t *testing.T) {
	for _, cfg := range []*config.Config{{}, {FakeMode: true}, {AuthzMode: config.AuthzModeGrants}} {
		deps := &RouterDeps{Config: cfg}
		handler, err := NewMCPHandler(deps, NewRouter(deps), mcphttp.Options{Concurrency: 1, CallTimeout: time.Second})
		require.Error(t, err)
		require.Nil(t, handler)
	}
}

func TestMCPHandlerServesOnePathAndMethod(t *testing.T) {
	handler := newMCPHandler(t, &RouterDeps{Config: &config.Config{ServiceToken: mcpToken}, ChunkStore: slowListStore{}})
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPost, "/mcp", http.StatusOK},
		{http.MethodGet, "/mcp", http.StatusMethodNotAllowed},
		{http.MethodHead, "/mcp", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/mcp", http.StatusMethodNotAllowed},
		{http.MethodPut, "/mcp", http.StatusMethodNotAllowed},
		{http.MethodOptions, "/mcp", http.StatusMethodNotAllowed},
		{http.MethodPost, "/", http.StatusNotFound},
		{http.MethodPost, "/mcp/", http.StatusNotFound},
		{http.MethodPost, "/mcp/tools", http.StatusNotFound},
		{http.MethodGet, "/documents", http.StatusNotFound},
		{http.MethodPost, "/ingest", http.StatusNotFound},
		{http.MethodGet, "/readyz", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, mcpRequest(t.Context(), tc.method, tc.path, mcpList))
		require.Equal(t, tc.status, w.Code, "%s %s", tc.method, tc.path)
		if tc.status == http.StatusMethodNotAllowed {
			require.Equal(t, http.MethodPost, w.Header().Get("Allow"))
		}
		require.Empty(t, w.Header().Get("Access-Control-Allow-Methods"))
	}
	router := NewRouter(&RouterDeps{Config: &config.Config{ServiceToken: mcpToken}})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, mcpRequest(t.Context(), http.MethodPost, "/mcp", mcpList))
	require.Equal(t, http.StatusNotFound, w.Code, "the API does not serve MCP")
}

type otherModeStore struct{ slowListStore }

func (otherModeStore) CorpusAuthzMode(context.Context) (string, error) {
	return config.AuthzModeGrants, nil
}

func TestMCPHandlerRefusesACorpusOfTheOtherMode(t *testing.T) {
	handler := newMCPHandler(t, &RouterDeps{Config: &config.Config{ServiceToken: mcpToken}, ChunkStore: otherModeStore{}})
	for _, body := range []string{mcpList, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, mcpRequest(t.Context(), http.MethodPost, "/mcp", body))
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.JSONEq(t, `{"error":"unavailable","message":"authorization mode mismatch"}`, w.Body.String())
	}
}

func TestMCPCallIsObservedAsAnAPIRequestOfItsCaller(t *testing.T) {
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		require.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context())))
		otel.SetTracerProvider(previous)
	})
	service := metrics.NewService(nil)
	handler := newMCPHandler(t, &RouterDeps{Config: &config.Config{ServiceToken: mcpToken}, ChunkStore: slowListStore{}, Metrics: service})
	logs.Reset()
	r := mcpRequest(t.Context(), http.MethodPost, "/mcp", mcpList)
	r.Header.Set("X-Request-ID", "observed-request")
	r.Header.Set("Authorization", "Bearer private-bearer")
	r.RemoteAddr = "192.0.2.7:4711"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "listed-document")

	var paths []string
	for line := range strings.Lines(logs.String()) {
		var entry struct {
			Message   string `json:"msg"`
			Path      string
			RequestID string `json:"request_id"`
			Remote    string `json:"remote_addr"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry.Message == "http request" {
			paths = append(paths, entry.Path)
			require.Equal(t, "observed-request", entry.RequestID)
			require.Equal(t, "192.0.2.7:4711", entry.Remote)
		}
	}
	require.Equal(t, []string{"/documents", "/mcp"}, paths)

	var counted strings.Builder
	require.NoError(t, service.Registry.WriteText(&counted))
	require.Contains(t, counted.String(), `quarry_http_requests_total{route="POST /mcp",code="200"} 1`)
	require.Contains(t, counted.String(), `quarry_http_requests_total{route="GET /documents",code="200"} 1`)

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	require.Equal(t, "GET /documents", spans[0].Name())
	require.Equal(t, "POST /mcp", spans[1].Name())
	require.Equal(t, spans[1].SpanContext().SpanID(), spans[0].Parent().SpanID())
	traced, err := json.Marshal(tracetest.SpanStubsFromReadOnlySpans(spans))
	require.NoError(t, err)
	for _, output := range []string{logs.String(), counted.String(), string(traced), w.Body.String()} {
		require.NotContains(t, output, mcpToken)
		require.NotContains(t, output, "private-bearer")
		require.NotContains(t, output, "quarry_list_documents")
	}
}

// The API request of a tool must not start the time that the server gives the
// answer, or a slow call would lose its answer.
func TestMCPCallMayTakeLongerThanTheWriteTimeout(t *testing.T) {
	handler := newMCPHandler(t, &RouterDeps{Config: &config.Config{ServiceToken: mcpToken}, ChunkStore: slowListStore{delay: 300 * time.Millisecond}})
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()
	r := mcpRequest(t.Context(), http.MethodPost, server.URL+"/mcp", mcpList)
	r.RequestURI = ""
	resp, err := server.Client().Do(r)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "listed-document")
}
