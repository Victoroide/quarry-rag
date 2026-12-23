package mcptools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readService serves one document and records what the tools send to it.
type readService struct {
	mu      sync.Mutex
	reads   []string
	deletes [][]string
	// ignoreIncarnation models an older service that does not know the argument.
	ignoreIncarnation bool
	// empty makes the list answer a page without documents.
	empty bool
	// ingestion is the attempts of the document, which the service reads only for a status.
	ingestion *client.DocumentIngestion
}

func (r *readService) readQueries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.reads...)
}

func (r *readService) deleteHeaders() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.deletes...)
}

func (r *readService) document(query string) client.DocumentIncarnationSummary {
	document := client.DocumentIncarnationSummary{DocumentSummary: client.DocumentSummary{
		ID: mcpDeleteID, DocType: "guide", Status: "completed", ChunkCount: 1,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}}
	if strings.Contains(query, "include_incarnation=true") && !r.ignoreIncarnation {
		document.Incarnation = mcpDeleteIncarnation
	}
	document.Ingestion = r.ingestion
	return document
}

func readServiceTools(t *testing.T, service *readService) *mcp.ClientSession {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.Method + " " + req.URL.Path {
		case "GET /documents":
			service.mu.Lock()
			service.reads = append(service.reads, req.URL.RawQuery)
			service.mu.Unlock()
			page := client.DocumentIncarnationPage{}
			if !service.empty {
				page.Documents, page.Count = []client.DocumentIncarnationSummary{service.document(req.URL.RawQuery)}, 1
			}
			assert.NoError(t, json.NewEncoder(w).Encode(page))
		case "GET /documents/" + mcpDeleteID:
			service.mu.Lock()
			service.reads = append(service.reads, req.URL.RawQuery)
			service.mu.Unlock()
			assert.NoError(t, json.NewEncoder(w).Encode(service.document(req.URL.RawQuery)))
		case "DELETE /documents/" + mcpDeleteID:
			service.mu.Lock()
			service.deletes = append(service.deletes, req.Header.Values("X-Document-Incarnation"))
			service.mu.Unlock()
			assert.NoError(t, json.NewEncoder(w).Encode(client.DeleteResponse{Deleted: true, DocID: mcpDeleteID}))
		default:
			t.Errorf("unexpected route %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return connectServer(t, config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second})
}

func callReadTool(t *testing.T, cs *mcp.ClientSession, name string, arguments map[string]any) map[string]any {
	t.Helper()
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	encoded, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(encoded, &body))
	return body
}

func advertisedTool(t *testing.T, cs *mcp.ClientSession, name string) *mcp.Tool {
	t.Helper()
	list, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range list.Tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("%s is not listed", name)
	return nil
}

func schemaOf(t *testing.T, value any) *jsonschema.Schema {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(encoded, &schema))
	return &schema
}

func TestReadToolsAdvertiseTheIncarnationArgumentAndField(t *testing.T) {
	cs := readServiceTools(t, new(readService))
	for _, name := range []string{"quarry_get_document", "quarry_list_documents"} {
		tool := advertisedTool(t, cs, name)
		input := schemaOf(t, tool.InputSchema)
		argument := input.Properties["include_incarnation"]
		require.NotNil(t, argument, "%s input", name)
		assert.Equal(t, "boolean", argument.Type)
		assert.Contains(t, argument.Description, "quarry_delete_document")
		assert.NotContains(t, input.Required, "include_incarnation", "the argument is optional")

		output := schemaOf(t, tool.OutputSchema)
		document := output
		if name == "quarry_list_documents" {
			require.NotNil(t, output.Properties["documents"])
			document = output.Properties["documents"].Items
			require.NotNil(t, document)
		}
		field := document.Properties["incarnation"]
		require.NotNil(t, field, "%s output must name incarnation at the top level of each summary", name)
		assert.Equal(t, "string", field.Type)
		assert.NotContains(t, document.Required, "incarnation", "the field is optional")
		assert.Contains(t, document.Properties, "document_id", "the embedded summary stays flat")
		assert.NotContains(t, document.Properties, "DocumentSummary", "an embedded struct must not become a nested key")
		assert.Contains(t, document.Required, "document_id")
	}
	deleteTool := advertisedTool(t, cs, "quarry_delete_document")
	assert.Contains(t, deleteTool.Description, "include_incarnation")
	deleteInput := schemaOf(t, deleteTool.InputSchema)
	assert.Contains(t, deleteInput.Properties["incarnation"].Description, "include_incarnation")
}

func TestReadToolOutputValidatesAgainstTheAdvertisedSchema(t *testing.T) {
	cs := readServiceTools(t, new(readService))
	for _, tc := range []struct {
		tool      string
		arguments map[string]any
		wantField bool
	}{
		{"quarry_get_document", map[string]any{"document_id": mcpDeleteID}, false},
		{"quarry_get_document", map[string]any{"document_id": mcpDeleteID, "include_incarnation": true}, true},
		{"quarry_list_documents", map[string]any{}, false},
		{"quarry_list_documents", map[string]any{"include_incarnation": true}, true},
	} {
		body := callReadTool(t, cs, tc.tool, tc.arguments)
		resolved, err := schemaOf(t, advertisedTool(t, cs, tc.tool).OutputSchema).Resolve(nil)
		require.NoError(t, err)
		require.NoError(t, resolved.Validate(body), "%s %v", tc.tool, tc.arguments)

		document := body
		if tc.tool == "quarry_list_documents" {
			documents, ok := body["documents"].([]any)
			require.True(t, ok)
			require.Len(t, documents, 1)
			document, ok = documents[0].(map[string]any)
			require.True(t, ok)
		}
		if tc.wantField {
			assert.Equal(t, mcpDeleteIncarnation, document["incarnation"])
			document["incarnation"] = 7
			assert.Error(t, resolved.Validate(body), "the schema constrains the field's type")
		} else {
			assert.NotContains(t, document, "incarnation")
		}
	}
}

func TestReadToolsSendTheExactQueryForEveryOptionCombination(t *testing.T) {
	for _, tc := range []struct {
		name      string
		arguments map[string]any
		query     string
	}{
		{"none", map[string]any{}, ""},
		{"incarnation", map[string]any{"include_incarnation": true}, "include_incarnation=true"},
		{"visibility", map[string]any{"include_index_visibility": true}, "include_index_visibility=true"},
		{"coverage", map[string]any{"include_pdf_coverage": true}, "include_pdf_coverage=true"},
		{"incarnation and visibility", map[string]any{"include_incarnation": true, "include_index_visibility": true}, "include_incarnation=true&include_index_visibility=true"},
		{"incarnation and coverage", map[string]any{"include_incarnation": true, "include_pdf_coverage": true}, "include_incarnation=true&include_pdf_coverage=true"},
		{"visibility and coverage", map[string]any{"include_index_visibility": true, "include_pdf_coverage": true}, "include_index_visibility=true&include_pdf_coverage=true"},
		{"all", map[string]any{"include_incarnation": true, "include_index_visibility": true, "include_pdf_coverage": true}, "include_incarnation=true&include_index_visibility=true&include_pdf_coverage=true"},
		{"false is not sent", map[string]any{"include_incarnation": false}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := new(readService)
			cs := readServiceTools(t, service)
			getArguments := map[string]any{"document_id": mcpDeleteID}
			for key, value := range tc.arguments {
				getArguments[key] = value
			}
			callReadTool(t, cs, "quarry_get_document", getArguments)
			callReadTool(t, cs, "quarry_list_documents", tc.arguments)
			listQuery := "limit=100"
			if tc.query != "" {
				listQuery = tc.query + "&limit=100"
			}
			assert.Equal(t, []string{tc.query, listQuery}, service.readQueries())
		})
	}
}

func TestDocumentCanBeReadAndDeletedWithToolsAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(t *testing.T, cs *mcp.ClientSession) string
	}{
		{"get", func(t *testing.T, cs *mcp.ClientSession) string {
			body := callReadTool(t, cs, "quarry_get_document", map[string]any{"document_id": mcpDeleteID, "include_incarnation": true})
			value, ok := body["incarnation"].(string)
			require.True(t, ok, "the get tool returns the incarnation")
			return value
		}},
		{"list", func(t *testing.T, cs *mcp.ClientSession) string {
			body := callReadTool(t, cs, "quarry_list_documents", map[string]any{"include_incarnation": true})
			documents, ok := body["documents"].([]any)
			require.True(t, ok)
			require.Len(t, documents, 1)
			document, ok := documents[0].(map[string]any)
			require.True(t, ok)
			value, ok := document["incarnation"].(string)
			require.True(t, ok, "the list tool returns the incarnation")
			return value
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := new(readService)
			cs := readServiceTools(t, service)
			incarnation := tc.read(t, cs)
			assert.Equal(t, mcpDeleteIncarnation, incarnation)
			require.Empty(t, service.deleteHeaders(), "reading never deletes")

			deleted := callReadTool(t, cs, "quarry_delete_document", map[string]any{"document_id": mcpDeleteID, "incarnation": incarnation})
			assert.Equal(t, true, deleted["deleted"])
			assert.Equal(t, [][]string{{mcpDeleteIncarnation}}, service.deleteHeaders(), "the service receives the value the read tool returned, once")
		})
	}
}

func TestReadToolsWithoutTheArgumentKeepTheirRequestsAndOutputs(t *testing.T) {
	service := new(readService)
	cs := readServiceTools(t, service)
	get := callReadTool(t, cs, "quarry_get_document", map[string]any{"document_id": mcpDeleteID})
	list := callReadTool(t, cs, "quarry_list_documents", map[string]any{})
	assert.Equal(t, []string{"", "limit=100"}, service.readQueries(), "no incarnation parameter is sent")
	assert.NotContains(t, get, "incarnation")
	documents, ok := list["documents"].([]any)
	require.True(t, ok)
	require.Len(t, documents, 1)
	document, ok := documents[0].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, document, "incarnation")
	assert.Equal(t, mcpDeleteID, document["document_id"])
	assert.Equal(t, "completed", document["status"])
}

func TestReadToolsAgainstAServiceThatIgnoresTheArgument(t *testing.T) {
	service := &readService{ignoreIncarnation: true}
	cs := readServiceTools(t, service)
	get := callReadTool(t, cs, "quarry_get_document", map[string]any{"document_id": mcpDeleteID, "include_incarnation": true})
	list := callReadTool(t, cs, "quarry_list_documents", map[string]any{"include_incarnation": true})
	assert.Equal(t, []string{"include_incarnation=true", "include_incarnation=true&limit=100"}, service.readQueries())
	assert.Equal(t, mcpDeleteID, get["document_id"])
	assert.NotContains(t, get, "incarnation")
	documents, ok := list["documents"].([]any)
	require.True(t, ok)
	require.Len(t, documents, 1)
	document, ok := documents[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, mcpDeleteID, document["document_id"])
	assert.NotContains(t, document, "incarnation")
}

func TestListToolReturnsAnArrayForAnEmptyPage(t *testing.T) {
	cs := readServiceTools(t, &readService{empty: true})
	for _, include := range []bool{false, true} {
		list := callReadTool(t, cs, "quarry_list_documents", map[string]any{"include_incarnation": include})
		assert.Equal(t, []any{}, list["documents"], "include_incarnation %v", include)
	}
}
