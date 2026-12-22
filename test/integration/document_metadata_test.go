package integration

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
	"go.yaml.in/yaml/v4/plugin/mergekey"
)

func TestIngestedMetadataIsReturnedOnRequest(t *testing.T) {
	c := durableDatabase(t)
	ingest := func(req *http.Request) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.IngestHandler(nil, c, nil, 1<<20)(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var result handler.IngestResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		return result.DocumentID
	}
	ingestJSON := func(body string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return ingest(req)
	}
	ingestFile := func(content, metadata string) string {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("file", "report.txt")
		require.NoError(t, err)
		_, err = file.Write([]byte(content))
		require.NoError(t, err)
		if metadata != "" {
			require.NoError(t, form.WriteField("metadata", metadata))
		}
		require.NoError(t, form.Close())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		return ingest(req)
	}
	want := map[string]string{
		ingestJSON(`{"content":"no metadata"}`): `{"doc_type":"document"}`,
		ingestJSON(`{"content":"nested","doc_type":"manual","metadata":{"source":{"address":"shelf 4","tags":["a",null,1.5]},"persona":"José 🗂"}}`): `{"doc_type":"manual","source":{"address":"shelf 4","tags":["a",null,1.5]},"persona":"José 🗂"}`,
		ingestJSON(`{"content":"replaced","doc_type":"manual","metadata":{"doc_type":"caller"}}`):                                                   `{"doc_type":"manual"}`,
		ingestFile("upload without metadata", ""):                                             `{"doc_type":"document","source_file":"report.txt"}`,
		ingestFile("upload with metadata", `{"owner":{"id":"名"},"source_file":"caller.txt"}`): `{"doc_type":"document","source_file":"report.txt","owner":{"id":"名"}}`,
	}

	openAPI, err := os.ReadFile("../../docs/openapi.yaml")
	require.NoError(t, err)
	var published struct {
		Components struct{ Schemas map[string]any }
	}
	require.NoError(t, yaml.Load(openAPI, &published, yaml.WithPlugin(mergekey.New(mergekey.WithDisable(true)))))
	validate := func(schema string, body []byte) {
		t.Helper()
		var value map[string]any
		require.NoError(t, json.Unmarshal(body, &value))
		require.NoError(t, documentResponseValidator(t, published.Components.Schemas, map[string]any{"$ref": "#/components/schemas/" + schema}).Validate(value))
	}
	type summary struct {
		ID          string          `json:"document_id"`
		Incarnation string          `json:"incarnation"`
		Metadata    json.RawMessage `json:"metadata"`
	}
	router := incarnationRouter(c)
	for id, metadata := range want {
		rec := incarnationRead(t, router, "/documents/"+id+"?include_metadata=true&include_incarnation=true", "incarnation-reader")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		validate("DocumentStatusResponse", rec.Body.Bytes())
		var doc summary
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
		require.JSONEq(t, metadata, string(doc.Metadata))
		require.NotEmpty(t, doc.Incarnation)

		rec = incarnationRead(t, router, "/documents/"+id, "incarnation-reader")
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), "metadata")
		require.Equal(t, http.StatusUnauthorized, incarnationRead(t, router, "/documents/"+id+"?include_metadata=true", "").Code)
	}
	rec := incarnationRead(t, router, "/documents?include_metadata=true&limit=100", "incarnation-reader")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	validate("DocumentInventoryResponse", rec.Body.Bytes())
	var page struct{ Documents []summary }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Documents, len(want))
	for _, doc := range page.Documents {
		require.JSONEq(t, want[doc.ID], string(doc.Metadata))
	}
}
