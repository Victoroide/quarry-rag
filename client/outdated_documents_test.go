package client_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/require"
)

func outdatedID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// outdatedServer answers pages by cursor: a page is the numbers of its documents
// and the number of its cursor, or 0 for the last page.
func outdatedServer(t *testing.T, queries *[]string, extraction string, pages map[string][2][]int) *client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*queries = append(*queries, r.URL.RawQuery)
		page, ok := pages[r.URL.Query().Get("after")]
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		documents := []json.RawMessage{}
		for _, n := range page[0] {
			documents = append(documents, json.RawMessage(fmt.Sprintf(`{"document_id":%q,"status":"completed","incarnation":%q%s}`, outdatedID(n), outdatedID(n+100), extraction)))
		}
		body := map[string]any{"documents": documents, "count": len(documents), "next_after": nil}
		if len(page[1]) > 0 {
			body["next_after"] = outdatedID(page[1][0])
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(server.Close)
	c, err := client.New(server.URL)
	require.NoError(t, err)
	return c
}

const outdatedField = `,"extraction":{"version":null,"outdated":true}`

func TestOutdatedDocumentsFollowsEmptyPagesToTheEnd(t *testing.T) {
	var queries []string
	c := outdatedServer(t, &queries, outdatedField, map[string][2][]int{
		"": {{}, {2}}, outdatedID(2): {{3}, {4}}, outdatedID(4): {{}, {6}}, outdatedID(6): {{7, 8}, {}},
	})
	var got []string
	for doc, err := range c.OutdatedDocuments(t.Context(), client.ListOptions{Collection: "archive"}) {
		require.NoError(t, err)
		require.Nil(t, doc.Extraction.Version)
		require.NotEmpty(t, doc.Incarnation)
		got = append(got, doc.ID)
	}
	require.Equal(t, []string{outdatedID(3), outdatedID(7), outdatedID(8)}, got)
	require.Equal(t, []string{
		"collection=archive&include_extraction=true&include_incarnation=true&limit=1000&outdated_extraction=true",
		"after=" + outdatedID(2) + "&collection=archive&include_extraction=true&include_incarnation=true&limit=1000&outdated_extraction=true",
		"after=" + outdatedID(4) + "&collection=archive&include_extraction=true&include_incarnation=true&limit=1000&outdated_extraction=true",
		"after=" + outdatedID(6) + "&collection=archive&include_extraction=true&include_incarnation=true&limit=1000&outdated_extraction=true",
	}, queries)

	queries = nil
	for _, err := range c.OutdatedDocuments(t.Context(), client.ListOptions{IncludeMetadata: true}) {
		require.NoError(t, err)
		break
	}
	require.Len(t, queries, 2, "the caller stops the requests")
	require.Contains(t, queries[0], "limit=100&")
}

func TestOutdatedDocumentsReportsWhyItStops(t *testing.T) {
	collect := func(c *client.Client) (ids []string, last error) {
		for doc, err := range c.OutdatedDocuments(t.Context(), client.ListOptions{}) {
			if last = err; err == nil {
				ids = append(ids, doc.ID)
			}
		}
		return ids, last
	}
	var queries []string
	// A server without the filter ignores it and lists every document.
	for _, field := range []string{"", `,"extraction":{"version":1,"outdated":false}`} {
		ids, err := collect(outdatedServer(t, &queries, field, map[string][2][]int{"": {{1}, {}}}))
		require.ErrorContains(t, err, "does not support the filter for outdated documents")
		require.Empty(t, ids)
	}
	ids, err := collect(outdatedServer(t, &queries, outdatedField, map[string][2][]int{"": {{1}, {2}}}))
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, []string{outdatedID(1)}, ids)
	_, err = collect(outdatedServer(t, &queries, outdatedField, map[string][2][]int{"": {{}, {2}}, outdatedID(2): {{}, {2}}}))
	require.ErrorContains(t, err, "does not advance")
}

func TestExtractionIsReadOnRequest(t *testing.T) {
	var queries []string
	c := outdatedServer(t, &queries, `,"extraction":{"version":2,"outdated":false}`, map[string][2][]int{"": {{1}, {}}})
	page, err := c.ListDocuments(t.Context(), client.ListOptions{IncludeExtraction: true})
	require.NoError(t, err)
	require.Equal(t, &client.DocumentExtraction{Version: new(2)}, page.Documents[0].Extraction)
	_, err = c.ListDocuments(t.Context(), client.ListOptions{})
	require.NoError(t, err)
	_, _ = c.GetDocumentWithOptions(t.Context(), outdatedID(1), client.DocumentOptions{IncludeExtraction: true})
	require.Equal(t, []string{"include_extraction=true&limit=100", "limit=100", "include_extraction=true"}, queries)
}
