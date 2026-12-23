package mcptools

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const syntheticRequestID = "0190aaaa-bbbb-7ccc-8ddd-eeeeffff0001"

func callToolError(t *testing.T, cs *mcp.ClientSession, name string, arguments map[string]any) string {
	t.Helper()
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	require.NoError(t, err)
	require.True(t, result.IsError, name)
	require.Nil(t, result.StructuredContent)
	return result.Content[0].(*mcp.TextContent).Text
}

func TestToolErrorNamesTheRequest(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", syntheticRequestID)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"overloaded","message":"too many concurrent queries"}`)
	}))
	defer s.Close()
	cs := connectServer(t, config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second})
	text := callToolError(t, cs, "quarry_query", map[string]any{"query": "synthetic question"})
	assert.Equal(t, "503 overloaded: too many concurrent queries (request "+syntheticRequestID+"); retry after 7s", text)
}

func TestToolErrorOfAResponseThatIsNotJSONNamesStatusAndType(t *testing.T) {
	const page = "<html>private proxy page for ticket 4711</html>"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Request-ID", syntheticRequestID)
		_, _ = io.WriteString(w, page)
	}))
	defer s.Close()
	cs := connectServer(t, config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second})
	for name, arguments := range map[string]map[string]any{
		"quarry_query":        {"query": "synthetic question"},
		"quarry_get_document": {"document_id": "00000000-0000-4000-8000-000000000001"},
	} {
		text := callToolError(t, cs, name, arguments)
		assert.NotEqual(t, "request failed", text, name)
		assert.Contains(t, text, "status 200", name)
		assert.Contains(t, text, "content type text/html", name)
		assert.Contains(t, text, syntheticRequestID, name)
		assert.NotContains(t, text, "proxy page", name)
		assert.NotContains(t, text, "4711", name)
		assert.NotContains(t, text, s.URL, name)
	}
}

func TestEmptyDocumentIDIsRefusedWithoutARequest(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s.Close()
	cs := connectServer(t, config{baseURL: s.URL, timeout: time.Second})
	for _, name := range []string{"quarry_get_document", "quarry_delete_document"} {
		text := callToolError(t, cs, name, map[string]any{"document_id": ""})
		assert.Equal(t, "document_id is required", text, name)
	}
	assert.Zero(t, calls.Load(), "an empty ID must not reach the service")
}

func TestQueryToolMaxChunksDescriptionAgreesWithTheSchema(t *testing.T) {
	cs, _ := newArgumentTestServer(t)
	listed, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range listed.Tools {
		if tool.Name != "quarry_query" {
			continue
		}
		encoded, marshalErr := json.Marshal(tool.InputSchema)
		require.NoError(t, marshalErr)
		var schema struct {
			Properties map[string]struct {
				Maximum     *float64 `json:"maximum"`
				Description string   `json:"description"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(encoded, &schema))
		prop := schema.Properties["max_chunks"]
		require.NotNil(t, prop.Maximum)
		assert.Contains(t, prop.Description, "0 to 100")
		assert.Contains(t, prop.Description, "above 100 is refused", "a value over the schema maximum is refused, not capped")
		assert.NotContains(t, prop.Description, "larger values are capped")
		return
	}
	t.Fatal("quarry_query is not listed")
}
