package mcptools

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryToolRestrictionValues(t *testing.T) {
	cs, recorder := newArgumentTestServer(t)
	const id = "10000000-0000-4000-8000-000000000001"

	tests := []struct {
		name      string
		arguments string
		wantBody  string // empty when the tool refuses the call
		wantError string
	}{
		{name: "no restriction", arguments: `{"query":"q"}`, wantBody: `{"query":"q"}`},
		{name: "null list", arguments: `{"query":"q","allowed_document_ids":null}`, wantError: "allowed_document_ids"},
		{name: "null entry", arguments: `{"query":"q","allowed_document_ids":[null]}`, wantError: "allowed_document_ids"},
		{name: "empty list", arguments: `{"query":"q","allowed_document_ids":[]}`, wantBody: `{"query":"q","allowed_document_ids":[]}`},
		{name: "one document", arguments: `{"query":"q","allowed_document_ids":["` + id + `"]}`, wantBody: `{"query":"q","allowed_document_ids":["` + id + `"]}`},
		{name: "null set", arguments: `{"query":"q","document_set_id":null}`, wantError: "document_set_id"},
		{name: "empty set", arguments: `{"query":"q","document_set_id":""}`, wantError: "document_set_id"},
		{name: "one set", arguments: `{"query":"q","document_set_id":"` + id + `"}`, wantBody: `{"query":"q","document_set_id":"` + id + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder.drain()
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_query", Arguments: json.RawMessage(tt.arguments)})
			require.NoError(t, err)
			requests := recorder.drain()
			if tt.wantBody == "" {
				assert.Empty(t, requests, "a refused call must not reach the service")
				require.True(t, result.IsError)
				require.NotEmpty(t, result.Content)
				text, ok := result.Content[0].(*mcp.TextContent)
				require.True(t, ok, "expected text error content, got %T", result.Content[0])
				assert.Contains(t, text.Text, `validating "arguments"`)
				assert.Contains(t, text.Text, tt.wantError)
				return
			}
			require.False(t, result.IsError, "%v", result.Content)
			require.Len(t, requests, 1)
			assert.JSONEq(t, tt.wantBody, requests[0].body)
		})
	}
}
