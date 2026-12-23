package mcptools

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The client removes only the credentials that it sends. This one sends none,
// so a removed token shows the work of the tools.
func TestNoToolReturnsTheToken(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"internal","message":"token synthetic-token failed"}`)
	}))
	defer s.Close()
	api, err := client.New(s.URL)
	require.NoError(t, err)
	server, err := New(api, Options{Token: "synthetic-token"})
	require.NoError(t, err)
	cs := connect(t, server)
	arguments := map[string]map[string]any{
		"quarry_query":           {"query": "synthetic question"},
		"quarry_list_documents":  {},
		"quarry_get_document":    {"document_id": mcpDeleteID},
		"quarry_delete_document": {"document_id": mcpDeleteID},
		"quarry_ingest_text":     {"content": "synthetic text"},
		"quarry_update_document": {"document_id": mcpDeleteID, "remove_metadata": []string{"draft"}},
	}
	listed, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, listed.Tools, len(arguments))
	for _, tool := range listed.Tools {
		require.Contains(t, arguments, tool.Name)
		assert.Equal(t, "500 internal: token [redacted] failed", callToolError(t, cs, tool.Name, arguments[tool.Name]), tool.Name)
	}
}
