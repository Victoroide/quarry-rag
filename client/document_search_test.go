package client_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// foundStore answers every search with the same documents and records it.
type foundStore struct {
	domain.ChunkStore
	found    domain.FoundDocuments
	searches []domain.DocumentSearch
}

func (s *foundStore) FindDocuments(_ context.Context, search domain.DocumentSearch) (domain.FoundDocuments, error) {
	s.searches = append(s.searches, search)
	return s.found, nil
}

func TestFindDocumentsRoundTrip(t *testing.T) {
	const first = "00000000-0000-4000-8000-000000000001"
	store := &foundStore{found: domain.FoundDocuments{
		Documents: []domain.DocumentSummary{{ID: first, DocType: "report", Status: "completed", Metadata: json.RawMessage(`{"number":9007199254740993}`)}},
		More:      true, Total: 7, NotCompleted: 2, Missing: []domain.MissingMetadata{{Key: "year", Documents: 3}},
	}}
	server := httptest.NewServer(handler.FindDocumentsHandler(store, time.Minute))
	defer server.Close()
	c, err := client.New(server.URL, client.WithExactMetadataNumbers())
	require.NoError(t, err)

	year := []client.MetadataCondition{{Key: "year", Op: "gte", Value: json.Number("9007199254740993")}}
	stored := []domain.MetadataCondition{{Key: "year", Op: domain.MetadataAtLeast, Value: json.Number("9007199254740993")}}
	for _, tc := range []struct {
		search client.DocumentSearch
		want   domain.DocumentSearch
	}{
		{client.DocumentSearch{Conditions: year}, domain.DocumentSearch{Conditions: stored, Limit: 100}},
		{client.DocumentSearch{Conditions: year, Limit: 5, CountOnly: true}, domain.DocumentSearch{Conditions: stored}},
		{
			client.DocumentSearch{Conditions: year, Collection: "contracts", DocType: "report", Limit: 5, After: first, IncludeMetadata: true},
			domain.DocumentSearch{Conditions: stored, Collection: "contracts", DocType: "report", Limit: 5, After: first, IncludeMetadata: true},
		},
	} {
		store.searches = nil
		found, findErr := c.FindDocuments(t.Context(), tc.search)
		require.NoError(t, findErr)
		require.Equal(t, []domain.DocumentSearch{tc.want}, store.searches)
		require.Len(t, found.Documents, 1)
		require.Equal(t, first, found.Documents[0].ID)
		if tc.search.IncludeMetadata {
			require.Equal(t, map[string]any{"number": json.Number("9007199254740993")}, found.Documents[0].Metadata)
		} else {
			require.Nil(t, found.Documents[0].Metadata)
		}
		next := first
		found.Documents = nil
		require.Equal(t, &client.FoundDocuments{Count: 1, Total: 7, NotCompleted: 2, Missing: []client.MissingMetadata{{Key: "year", Documents: 3}}, NextAfter: &next}, found)
	}

	for name, tc := range map[string]struct {
		search  client.DocumentSearch
		message string
	}{
		"no conditions": {client.DocumentSearch{Collection: "contracts"}, "filter_metadata must have 1 to 8 conditions; leave it out for no filter"},
		"large limit":   {client.DocumentSearch{Conditions: year, Limit: 101}, "limit must be between 0 and 100"},
		"small limit":   {client.DocumentSearch{Conditions: year, Limit: -1}, "limit must be between 0 and 100"},
	} {
		t.Run(name, func(t *testing.T) {
			_, refused := c.FindDocuments(t.Context(), tc.search)
			var apiErr *client.APIError
			require.ErrorAs(t, refused, &apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Equal(t, tc.message, apiErr.Message)
		})
	}
}

func TestFindDocumentsContract(t *testing.T) {
	compareJSONTypes(t, reflect.TypeFor[client.MissingMetadata](), reflect.TypeFor[domain.MissingMetadata]())
	// The client reads every field of an answer, and an answer has every field.
	var request, answer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		request = r.Method + " " + r.URL.String() + " " + string(body)
		rec := httptest.NewRecorder()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		handler.FindDocumentsHandler(&foundStore{found: domain.FoundDocuments{Missing: []domain.MissingMetadata{{Key: "a"}}}}, time.Minute)(rec, r)
		answer = rec.Body.String()
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, answer)
	}))
	defer server.Close()
	c, err := client.New(server.URL)
	require.NoError(t, err)
	found, err := c.FindDocuments(t.Context(), client.DocumentSearch{Conditions: []client.MetadataCondition{{Key: "a", Op: "eq", Value: true}}})
	require.NoError(t, err)
	require.Equal(t, `POST /documents/search {"filter_metadata":[{"key":"a","op":"eq","value":true}]}`, request)
	encoded, err := json.Marshal(found)
	require.NoError(t, err)
	require.JSONEq(t, answer, string(encoded))
}
