package mcptools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/require"
)

// TestListToolReadsOnUntilItHasOutdatedDocuments serves 5 examined pages, of which
// the second and the last hold outdated documents.
func TestListToolReadsOnUntilItHasOutdatedDocuments(t *testing.T) {
	id := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }
	outdated := map[int]bool{3: true, 4: true, 9: true}
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		require.Equal(t, "true", r.URL.Query().Get("outdated_extraction"))
		first := 1
		if after := r.URL.Query().Get("after"); after != "" {
			_, err := fmt.Sscanf(after[24:], "%d", &first)
			require.NoError(t, err)
			first++
		}
		last := first + first%2 // Pages end at even numbers.
		documents := []any{}
		for n := first; n <= min(last, 9); n++ {
			if outdated[n] {
				documents = append(documents, map[string]any{"document_id": id(n), "status": "completed", "incarnation": id(n), "extraction": map[string]any{"version": nil, "outdated": true}})
			}
		}
		body := map[string]any{"documents": documents, "count": len(documents), "next_after": nil}
		if last < 9 {
			body["next_after"] = id(last)
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(body))
	}))
	t.Cleanup(server.Close)
	cs := connectServer(t, config{baseURL: server.URL, token: "synthetic-token", timeout: time.Second})

	list := func(arguments map[string]any) (ids []string, next any) {
		t.Helper()
		arguments["outdated_extraction"] = true
		body := callReadTool(t, cs, "quarry_list_documents", arguments)
		documents, ok := body["documents"].([]any)
		require.True(t, ok)
		for _, entry := range documents {
			document, isObject := entry.(map[string]any)
			require.True(t, isObject)
			require.NotContains(t, document, "incarnation")
			require.Equal(t, map[string]any{"version": nil, "outdated": true}, document["extraction"])
			ids = append(ids, document["document_id"].(string))
		}
		return ids, body["next_after"]
	}
	ids, next := list(map[string]any{})
	require.Equal(t, []string{id(3), id(4), id(9)}, ids)
	require.Nil(t, next)
	require.Equal(t, 5, requests)

	// A cursor in the middle of a page loses no document.
	ids, next = list(map[string]any{"limit": 1})
	require.Equal(t, []string{id(3)}, ids)
	require.Equal(t, id(3), next)
	ids, _ = list(map[string]any{"after": next})
	require.Equal(t, []string{id(4), id(9)}, ids)
	ids, next = list(map[string]any{"after": id(9)})
	require.Empty(t, ids)
	require.Nil(t, next)
}

func TestReadToolsRequestTheExtractionVersion(t *testing.T) {
	service := new(readService)
	cs := readServiceTools(t, service)
	callReadTool(t, cs, "quarry_get_document", map[string]any{"document_id": mcpDeleteID, "include_extraction": true})
	callReadTool(t, cs, "quarry_list_documents", map[string]any{"include_extraction": true})
	require.Equal(t, []string{"include_extraction=true", "include_extraction=true&limit=100"}, service.readQueries())
}

func TestGetDocumentShowsTheAttemptsOfAProcessingDocument(t *testing.T) {
	next := time.Date(2026, 1, 2, 3, 9, 5, 0, time.UTC)
	service := &readService{ingestion: &client.DocumentIngestion{Attempt: 2, MaxAttempts: 5, NextAttemptAt: &next}}
	cs := readServiceTools(t, service)
	body := callReadTool(t, cs, "quarry_get_document", map[string]any{"document_id": mcpDeleteID})
	require.Equal(t, map[string]any{"attempt": float64(2), "max_attempts": float64(5), "next_attempt_at": "2026-01-02T03:09:05Z"}, body["ingestion"])
	require.Contains(t, advertisedTool(t, cs, "quarry_get_document").Description, "attempts")

	service.ingestion = nil
	require.NotContains(t, callReadTool(t, cs, "quarry_get_document", map[string]any{"document_id": mcpDeleteID}), "ingestion", "an older service or a finished document has none")
}
