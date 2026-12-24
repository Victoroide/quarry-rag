package mcptools

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const (
	foundPage = `{"documents":[{"document_id":"` + mcpDeleteID + `","doc_type":"report","collection":"contracts","status":"completed","metadata":{"private":"text"}}],
		"count":1,"total":41,"not_completed":2,"missing":[{"key":"end","documents":12}],"next_after":"` + mcpDeleteID + `"}`
	endCondition = `{"key":"end","op":"gte","value":"2027-01-01"}`
)

func (f *filterServer) list(t *testing.T, arguments string) *mcp.CallToolResult {
	t.Helper()
	result, err := f.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_list_documents", Arguments: json.RawMessage(arguments)})
	require.NoError(t, err)
	return result
}

func TestListToolFindsAndCountsByMetadata(t *testing.T) {
	f := newFilterServer(t)
	f.respond = func(w http.ResponseWriter) { _, _ = io.WriteString(w, foundPage) }
	for arguments, sent := range map[string]string{
		`{"filter_metadata":[` + endCondition + `]}`: `{"filter_metadata":[` + endCondition + `],"limit":100}`,
		`{"filter_metadata":[{"key":"n","op":"in","value":[9007199254740993,1.50,true]}],"collection":"contracts","filter_doc_type":"report","limit":7.0,"after":"` + mcpDeleteID + `"}`: `{"filter_metadata":[{"key":"n","op":"in","value":[9007199254740993,1.50,true]}],"collection":"contracts","filter_doc_type":"report","limit":7,"after":"` + mcpDeleteID + `"}`,
	} {
		result := f.list(t, arguments)
		require.False(t, result.IsError, result.Content)
		requests := f.recorder.drain()
		require.Len(t, requests, 1)
		require.Equal(t, http.MethodPost, requests[0].method)
		require.Equal(t, "/documents/search", requests[0].path)
		require.Equal(t, sent, requests[0].body)

		encoded, err := json.Marshal(result.StructuredContent)
		require.NoError(t, err)
		var answer map[string]any
		require.NoError(t, json.Unmarshal(encoded, &answer))
		require.InDelta(t, 41, answer["total"], 0)
		require.InDelta(t, 2, answer["not_completed"], 0)
		require.Equal(t, []any{map[string]any{"key": "end", "documents": float64(12)}}, answer["missing"])
		require.Equal(t, mcpDeleteID, answer["next_after"])
		require.Len(t, answer["documents"], 1)
		require.NotContains(t, string(encoded), "private", "the list never holds metadata")
	}
}

func TestListToolRefusesWhatASearchCannotDo(t *testing.T) {
	f := newFilterServer(t)
	for arguments, message := range map[string]string{
		`{"filter_metadata":[` + endCondition + `],"include_incarnation":true}`:      "filter_metadata cannot be combined with an include_ option or outdated_extraction",
		`{"filter_metadata":[` + endCondition + `],"include_extraction":true}`:       "filter_metadata cannot be combined with an include_ option or outdated_extraction",
		`{"filter_metadata":[` + endCondition + `],"include_index_visibility":true}`: "filter_metadata cannot be combined with an include_ option or outdated_extraction",
		`{"filter_metadata":[` + endCondition + `],"include_pdf_coverage":true}`:     "filter_metadata cannot be combined with an include_ option or outdated_extraction",
		`{"filter_metadata":[` + endCondition + `],"outdated_extraction":true}`:      "filter_metadata cannot be combined with an include_ option or outdated_extraction",
		`{"filter_doc_type":"report"}`:                                               "filter_doc_type requires filter_metadata",
		`{"filter_metadata":null}`:                                                   "filter_metadata",
		`{"filter_metadata":[]}`:                                                     "filter_metadata",
	} {
		result := f.list(t, arguments)
		require.True(t, result.IsError, arguments)
		text, ok := result.Content[0].(*mcp.TextContent)
		require.True(t, ok)
		require.Contains(t, text.Text, message)
	}
	require.Empty(t, f.recorder.drain(), "a refused call sends no request")
}

func TestListToolWithoutConditionsHasNoNumbers(t *testing.T) {
	f := newFilterServer(t)
	f.respond = func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"documents":[],"count":0,"next_after":null}`) }
	result := f.list(t, `{}`)
	require.False(t, result.IsError, result.Content)
	require.Equal(t, map[string]any{"documents": []any{}, "next_after": nil}, result.StructuredContent)
	requests := f.recorder.drain()
	require.Len(t, requests, 1)
	require.Equal(t, http.MethodGet, requests[0].method)
	require.Equal(t, "/documents", requests[0].path)

	tool := advertisedTool(t, f.session, "quarry_list_documents")
	encoded, err := json.Marshal(tool.InputSchema)
	require.NoError(t, err)
	var input jsonschema.Schema
	require.NoError(t, json.Unmarshal(encoded, &input))
	require.Empty(t, input.Required)
	filter := input.Properties["filter_metadata"]
	require.Equal(t, "array", filter.Type)
	require.Equal(t, 8, *filter.MaxItems)
	require.Contains(t, tool.Description, "count")
	for _, phrase := range []string{"total", "missing", "not_completed", "quarry_get_document"} {
		require.Contains(t, filter.Description, phrase)
	}
}
