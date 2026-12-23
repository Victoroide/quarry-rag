package mcptools

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	aliceID = "00000000-0000-4000-8000-0000000000aa"
	tenant  = "00000000-0000-4000-8000-0000000000cc"
)

type config struct {
	baseURL  string
	token    string
	timeout  time.Duration
	readOnly bool
}

func newServer(cfg config) (*mcp.Server, error) {
	api, err := client.New(cfg.baseURL, client.WithServiceToken(cfg.token), client.WithTimeout(cfg.timeout), client.WithExactMetadataNumbers())
	if err != nil {
		return nil, err
	}
	return New(api, Options{Token: cfg.token, ReadOnly: cfg.readOnly})
}

func connectServer(t *testing.T, cfg config) *mcp.ClientSession {
	t.Helper()
	s, err := newServer(cfg)
	require.NoError(t, err)
	return connect(t, s)
}

func connect(t *testing.T, s *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.Connect(t.Context(), st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ss.Close()) })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })
	assert.Equal(t, "quarry", cs.InitializeResult().ServerInfo.Name)
	assert.NotEmpty(t, cs.InitializeResult().ServerInfo.Version)
	return cs
}

// toolResultText returns the text of the first content item of a tool result.
func toolResultText(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return ""
	}
	return text.Text
}

type recordedHTTPRequest struct {
	method   string
	path     string
	rawQuery string
	body     string
}

type httpRequestRecorder struct {
	mu       sync.Mutex
	requests []recordedHTTPRequest
}

func (r *httpRequestRecorder) record(req recordedHTTPRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req)
}

func (r *httpRequestRecorder) drain() []recordedHTTPRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]recordedHTTPRequest(nil), r.requests...)
	r.requests = nil
	return out
}

func newArgumentTestServer(t *testing.T) (*mcp.ClientSession, *httpRequestRecorder) {
	t.Helper()
	recorder := new(httpRequestRecorder)

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		recorder.record(recordedHTTPRequest{
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			body:     string(body),
		})
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /documents":
			_, _ = io.WriteString(w, `{"documents":[],"count":0,"next_after":null}`)
		case "POST /query":
			_, _ = io.WriteString(w, `{"answer":"ok","finish_reason":"stop","mode":"auto","chunks_used":0,"context_chunks":0,"scored_chunks":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not_found","message":"unexpected route"}`)
		}
	}))
	t.Cleanup(s.Close)

	cs := connectServer(t, config{
		baseURL: s.URL,
		token:   "synthetic-token",
		timeout: time.Second,
	})
	return cs, recorder
}
