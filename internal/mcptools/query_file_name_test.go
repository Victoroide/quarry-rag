package mcptools

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryToolFileNames(t *testing.T) {
	var body string
	respond := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"answer":"ok","finish_reason":"stop","mode":"GLOBAL","chunks_used":2,"scored_chunks":[`+
			`{"doc_id":"a","doc_type":"guide","text":"one","file_name":"annual report.pdf"},{"doc_id":"b","doc_type":"guide","text":"two"}]}`)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		body = string(sent)
		w.Header().Set("Content-Type", "application/json")
		respond(w)
	}))
	t.Cleanup(s.Close)
	cs := connectServer(t, config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second})
	call := func(arguments string) *mcp.CallToolResult {
		t.Helper()
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_query", Arguments: json.RawMessage(arguments)})
		require.NoError(t, err)
		return result
	}

	listed, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var input, output jsonschema.Schema
	for _, tool := range listed.Tools {
		if tool.Name != "quarry_query" {
			continue
		}
		for schema, raw := range map[*jsonschema.Schema]any{&input: tool.InputSchema, &output: tool.OutputSchema} {
			encoded, marshalErr := json.Marshal(raw)
			require.NoError(t, marshalErr)
			require.NoError(t, json.Unmarshal(encoded, schema))
		}
	}
	require.Contains(t, input.Properties, "include_file_name")
	require.Equal(t, "boolean", input.Properties["include_file_name"].Type)
	require.Contains(t, input.Properties["include_file_name"].Description, "supplied by whoever uploaded the document")
	require.NotContains(t, input.Required, "include_file_name")
	require.Contains(t, output.Properties, "chunks")
	chunk := output.Properties["chunks"].Items
	require.Contains(t, chunk.Properties, "file_name")
	require.NotContains(t, chunk.Required, "file_name")

	result := call(`{"query":"q","include_file_name":true}`)
	require.False(t, result.IsError)
	require.JSONEq(t, `{"query":"q","include_file_name":true}`, body)
	chunks := jsonObject(t, result.StructuredContent)["chunks"].([]any)
	require.Len(t, chunks, 2)
	require.Equal(t, "annual report.pdf", chunks[0].(map[string]any)["file_name"])
	require.NotContains(t, chunks[1], "file_name")

	require.False(t, call(`{"query":"q"}`).IsError)
	require.JSONEq(t, `{"query":"q"}`, body, "a server without the option still accepts other queries")

	respond = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"validation","message":"unknown field \"include_file_name\""}`)
	}
	result = call(`{"query":"q","include_file_name":true}`)
	require.True(t, result.IsError)
	require.Contains(t, toolResultText(result), `unknown field "include_file_name"`)
}
