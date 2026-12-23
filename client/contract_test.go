package client_test

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type summaryStore struct {
	domain.ChunkStore
	docs []domain.DocumentSummary
}

func (s summaryStore) StreamDocuments(context.Context, func(domain.DocumentSummary) error) error {
	return nil
}

func (s summaryStore) ListDocumentsPage(context.Context, string, int) ([]domain.DocumentSummary, error) {
	return s.docs, nil
}

func (s summaryStore) GetDocumentSummary(_ context.Context, id domain.DocumentID) (*domain.DocumentSummary, error) {
	for i := range s.docs {
		if s.docs[i].ID == string(id) {
			return &s.docs[i], nil
		}
	}
	return &s.docs[0], nil
}

func (s summaryStore) WithDocumentIncarnations() domain.DocumentLister { return s }

func (s summaryStore) WithDocumentMetadata() domain.DocumentLister { return s }

func TestDocumentPageRoundTrip(t *testing.T) {
	observedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	doc := domain.DocumentSummary{ID: "00000000-0000-4000-8000-000000000001", DocType: "guide", Collection: "tenant-a", Status: "completed", ChunkCount: 3, PDFCoverage: domain.PDFPartial, IndexVisibility: domain.VisibilityTransactional, IndexVisibilityObservedAt: &observedAt}
	server := httptest.NewServer(handler.ListDocumentsHandler(summaryStore{docs: []domain.DocumentSummary{doc}}))
	defer server.Close()
	c, err := client.New(server.URL)
	require.NoError(t, err)
	page, err := c.ListDocuments(t.Context(), client.ListOptions{Limit: 1, IncludeIndexVisibility: true, IncludePDFCoverage: true})
	require.NoError(t, err)
	require.Len(t, page.Documents, 1)
	encoded, err := json.Marshal(page.Documents[0])
	require.NoError(t, err)
	expected, err := json.Marshal(doc)
	require.NoError(t, err)
	assert.JSONEq(t, string(expected), string(encoded))
	assert.Equal(t, 1, page.Count)
	require.NotNil(t, page.NextAfter)
	assert.Equal(t, doc.ID, *page.NextAfter)
	defaultPage, err := c.ListDocuments(t.Context(), client.ListOptions{Limit: 1})
	require.NoError(t, err)
	require.Len(t, defaultPage.Documents, 1)
	assert.Empty(t, defaultPage.Documents[0].PDFCoverage)
}

func TestDocumentStatusRoundTrip(t *testing.T) {
	for _, collection := range []string{"", "tenant-a"} {
		t.Run(collection, func(t *testing.T) {
			doc := domain.DocumentSummary{ID: "00000000-0000-4000-8000-000000000001", Incarnation: "00000000-0000-4000-8000-000000000002", Collection: collection, Status: "processing"}
			if collection != "" {
				doc.PDFCoverage = domain.PDFPending
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /documents/{doc_id}", handler.DocumentStatusHandler(summaryStore{docs: []domain.DocumentSummary{doc}}))
			server := httptest.NewServer(mux)
			defer server.Close()
			c, err := client.New(server.URL)
			require.NoError(t, err)
			summary, err := c.GetDocumentWithIndexVisibility(t.Context(), doc.ID)
			require.NoError(t, err)
			assert.Empty(t, summary.PDFCoverage)
			assert.Equal(t, "unknown", summary.IndexVisibility)
			assert.Nil(t, summary.IndexVisibilityObservedAt)
			summary, err = c.GetDocumentWithPDFCoverage(t.Context(), doc.ID)
			require.NoError(t, err)
			assert.Empty(t, summary.IndexVisibility)
			observed, err := c.GetDocumentWithIndexVisibilityAndPDFCoverage(t.Context(), doc.ID)
			require.NoError(t, err)
			assert.Equal(t, "unknown", observed.IndexVisibility)
			assert.Equal(t, summary.PDFCoverage, observed.PDFCoverage)
			both, err := c.GetDocumentWithIncarnationAndPDFCoverage(t.Context(), doc.ID)
			require.NoError(t, err)
			assert.Equal(t, doc.Incarnation, both.Incarnation)
			assert.Equal(t, summary.PDFCoverage, both.PDFCoverage)
			encoded, err := json.Marshal(summary)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(encoded, &fields))
			assert.Equal(t, collection, fields["collection"])
			assert.Equal(t, doc.ID, summary.ID)
			assert.Equal(t, "processing", summary.Status)
			if collection != "" {
				assert.Equal(t, "pending", fields["pdf_coverage"])
			} else {
				assert.NotContains(t, fields, "pdf_coverage")
			}
		})
	}
}

func TestDocumentMetadataContract(t *testing.T) {
	firstID := "00000000-0000-4000-8000-000000000001"
	secondID := "00000000-0000-4000-8000-000000000002"
	incarnation := "00000000-0000-4000-8000-000000000009"
	rawMeta := json.RawMessage(`{"doc_type":"guide","source_file":"notes.txt","owner":{"name":"José","level":3},"tags":["a","b"],"active":true}`)
	docs := []domain.DocumentSummary{
		{ID: firstID, DocType: "guide", Collection: "tenant-a", Status: "completed", Incarnation: incarnation, Metadata: rawMeta},
		{ID: secondID, DocType: "guide", Collection: "tenant-a", Status: "processing", Incarnation: incarnation},
	}
	wantMeta := map[string]any{
		"doc_type":    "guide",
		"source_file": "notes.txt",
		"owner":       map[string]any{"name": "José", "level": float64(3)},
		"tags":        []any{"a", "b"},
		"active":      true,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /documents", handler.ListDocumentsHandler(summaryStore{docs: docs}))
	mux.HandleFunc("GET /documents/{doc_id}", handler.DocumentStatusHandler(summaryStore{docs: docs}))
	server := httptest.NewServer(mux)
	defer server.Close()

	c, err := client.New(server.URL)
	require.NoError(t, err)

	got, err := c.GetDocumentWithOptions(t.Context(), firstID, client.DocumentOptions{IncludeIncarnation: true, IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, incarnation, got.Incarnation)
	assert.Equal(t, wantMeta, got.Metadata)

	emptyDoc, err := c.GetDocumentWithOptions(t.Context(), secondID, client.DocumentOptions{IncludeMetadata: true})
	require.NoError(t, err)
	require.NotNil(t, emptyDoc.Metadata)
	assert.Empty(t, emptyDoc.Metadata)

	withoutMeta, err := c.GetDocumentWithOptions(t.Context(), firstID, client.DocumentOptions{})
	require.NoError(t, err)
	assert.Nil(t, withoutMeta.Metadata)

	// Zero Limit defaults to 100, which is within the metadata page limit.
	page, err := c.ListDocuments(t.Context(), client.ListOptions{IncludeMetadata: true})
	require.NoError(t, err)
	require.Len(t, page.Documents, 2)
	assert.Equal(t, wantMeta, page.Documents[0].Metadata)
	require.NotNil(t, page.Documents[1].Metadata)
	assert.Empty(t, page.Documents[1].Metadata)
	require.NotNil(t, page.NextAfter)
	assert.Equal(t, secondID, *page.NextAfter)

	// Limit above 100 returns the server's validation error.
	_, err = c.ListDocuments(t.Context(), client.ListOptions{Limit: 101, IncludeMetadata: true})
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "validation", apiErr.Code)
	assert.Equal(t, "include_metadata requires limit between 1 and 100", apiErr.Message)

	// Grants mode refuses include_metadata on both routes with 400.
	principal := domain.Principal{ID: "00000000-0000-4000-8000-000000000010", TenantID: "00000000-0000-4000-8000-000000000020"}
	withSubject := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ctx := middleware.ContextWithSubject(r.Context(), middleware.VerifiedSubject{
				Principal: principal,
				ExpiresAt: time.Now().Add(time.Minute),
			})
			next(w, r.WithContext(ctx))
		}
	}
	grantsMux := http.NewServeMux()
	grantsMux.HandleFunc("GET /documents", withSubject(handler.ListDocumentsHandler(summaryStore{docs: docs}, handler.WithScopedListing())))
	grantsMux.HandleFunc("GET /documents/{doc_id}", withSubject(handler.DocumentStatusHandler(summaryStore{docs: docs}, handler.WithScopedStatus())))
	grantsServer := httptest.NewServer(grantsMux)
	defer grantsServer.Close()

	gc, err := client.New(grantsServer.URL)
	require.NoError(t, err)
	for name, call := range map[string]func() error{
		"get": func() error {
			_, e := gc.GetDocumentWithOptions(t.Context(), firstID, client.DocumentOptions{IncludeMetadata: true})
			return e
		},
		"list": func() error {
			_, e := gc.ListDocuments(t.Context(), client.ListOptions{Limit: 10, IncludeMetadata: true})
			return e
		},
	} {
		t.Run("grants_"+name, func(t *testing.T) {
			var grantsErr *client.APIError
			require.ErrorAs(t, call(), &grantsErr)
			assert.Equal(t, http.StatusBadRequest, grantsErr.StatusCode)
			assert.Equal(t, "validation", grantsErr.Code)
			assert.Equal(t, "include_metadata is unavailable with AUTHZ_MODE=grants", grantsErr.Message)
		})
	}
}

func TestJSONContract(t *testing.T) {
	for _, pair := range []struct{ local, remote any }{
		{client.IngestRequest{}, handler.IngestRequest{}},
		{client.IngestResponse{}, handler.IngestResponse{}},
		{client.QueryRequest{}, handler.QueryRequest{}},
		{client.QueryResponse{}, handler.QueryResponse{}},
		{client.QueryStreamContext{}, handler.QueryStreamContext{}},
		{client.QueryStreamDone{}, handler.QueryStreamDone{}},
		{client.ScoredChunkResponse{}, handler.ScoredChunkResponse{}},
		{client.TokenUsage{}, domain.TokenUsage{}},
		{client.DeleteResponse{}, handler.DeleteResponse{}},
		{client.DocumentChangeRequest{}, handler.DocumentChangeRequest{}},
		{client.DeletionModeResponse{}, handler.DeletionModeResponse{}},
		{client.FileURL{}, handler.FileResponse{}},
		{client.ErrorResponse{}, handler.APIError{}},
	} {
		t.Run(reflect.TypeOf(pair.local).Name(), func(t *testing.T) {
			compareJSONTypes(t, reflect.TypeOf(pair.local), reflect.TypeOf(pair.remote))
		})
	}
	t.Run("DocumentSummary", func(t *testing.T) {
		localFields := jsonFields(reflect.TypeFor[client.DocumentSummary]())
		remoteFields := jsonFields(reflect.TypeFor[domain.DocumentSummary]())
		metaField, ok := localFields["metadata"]
		require.True(t, ok, "client.DocumentSummary must define metadata")
		require.Equal(t, "metadata,omitzero", metaField.Tag.Get("json"))
		require.Equal(t, reflect.TypeFor[map[string]any](), metaField.Type)
		delete(localFields, "metadata")
		require.Len(t, localFields, len(remoteFields), "JSON fields must match in both directions")
		for name, r := range remoteFields {
			l, exists := localFields[name]
			require.True(t, exists, "missing JSON field %s", name)
			require.Equal(t, r.Tag.Get("json"), l.Tag.Get("json"))
			compareJSONTypes(t, l.Type, r.Type)
		}
		serverMeta := jsonFields(reflect.TypeFor[domain.DocumentMetadataSummary]())
		require.Contains(t, serverMeta, "metadata")
	})
	t.Run("DocumentChangeResponse", func(t *testing.T) {
		// The service answers with the stored text, which the client decodes into a map.
		localFields := jsonFields(reflect.TypeFor[client.DocumentChangeResponse]())
		remoteFields := jsonFields(reflect.TypeFor[handler.DocumentChangeResponse]())
		require.Equal(t, reflect.TypeFor[map[string]any](), localFields["metadata"].Type)
		require.Equal(t, reflect.TypeFor[json.RawMessage](), remoteFields["metadata"].Type)
		delete(localFields, "metadata")
		delete(remoteFields, "metadata")
		require.Len(t, localFields, len(remoteFields), "JSON fields must match in both directions")
		for name, r := range remoteFields {
			l, exists := localFields[name]
			require.True(t, exists, "missing JSON field %s", name)
			require.Equal(t, r.Tag.Get("json"), l.Tag.Get("json"))
			compareJSONTypes(t, l.Type, r.Type)
		}
	})
	t.Run("ExtractionErrorResponse", func(t *testing.T) {
		// The extraction envelope is anonymous; read its declared type from the source.
		file, err := parser.ParseFile(token.NewFileSet(), "../internal/api/handler/extract_errors.go", nil, 0)
		require.NoError(t, err)
		var declarations []*ast.StructType
		ast.Inspect(file, func(node ast.Node) bool {
			if s, ok := node.(*ast.StructType); ok {
				declarations = append(declarations, s)
			}
			return true
		})
		require.Len(t, declarations, 1)
		var fields []reflect.StructField
		for _, f := range declarations[0].Fields.List {
			kind, ok := f.Type.(*ast.Ident)
			require.True(t, ok)
			require.Equal(t, "string", kind.Name)
			require.Len(t, f.Names, 1)
			tag, err := strconv.Unquote(f.Tag.Value)
			require.NoError(t, err)
			fields = append(fields, reflect.StructField{Name: f.Names[0].Name, Type: reflect.TypeFor[string](), Tag: reflect.StructTag(tag)})
		}
		compareJSONTypes(t, reflect.TypeFor[client.ExtractionErrorResponse](), reflect.StructOf(fields))
	})
}

func compareJSONTypes(t *testing.T, local, remote reflect.Type) {
	t.Helper()
	require.Equal(t, remote.Kind(), local.Kind())
	switch local.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		compareJSONTypes(t, local.Elem(), remote.Elem())
	case reflect.Map:
		compareJSONTypes(t, local.Key(), remote.Key())
		compareJSONTypes(t, local.Elem(), remote.Elem())
	case reflect.Struct:
		left, right := jsonFields(local), jsonFields(remote)
		require.Len(t, left, len(right), "JSON fields must match in both directions")
		for name, r := range right {
			l, ok := left[name]
			require.True(t, ok, "missing JSON field %s", name)
			require.Equal(t, r.Tag.Get("json"), l.Tag.Get("json"))
			compareJSONTypes(t, l.Type, r.Type)
		}
	}
}

func jsonFields(typ reflect.Type) map[string]reflect.StructField {
	result := map[string]reflect.StructField{}
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.IsExported() && f.Tag.Get("json") != "-" {
			result[strings.Split(f.Tag.Get("json"), ",")[0]] = f
		}
	}
	return result
}
