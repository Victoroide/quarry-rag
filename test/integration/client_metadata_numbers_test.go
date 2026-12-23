package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Go client reads from PostgreSQL the digits that the service stored when
// it is built with WithExactMetadataNumbers, and a float64 otherwise.
func TestClientReadsMetadataNumbersFromPostgreSQLWithEveryDigit(t *testing.T) {
	c := durableDatabase(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(
		`{"content":"client numbers","metadata":{"order_id":1234567890123456789,"amount":0.12345678901234567891,"price":10.50,"nested":{"id":9007199254740993},"list":[12345678901234567890.5]}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.IngestHandler(nil, c, nil, 1<<20)(rec, req)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var accepted handler.IngestResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &accepted))

	server := httptest.NewServer(incarnationRouter(c))
	defer server.Close()
	exact, err := client.New(server.URL, client.WithServiceToken("incarnation-reader"), client.WithExactMetadataNumbers())
	require.NoError(t, err)
	plain, err := client.New(server.URL, client.WithServiceToken("incarnation-reader"))
	require.NoError(t, err)

	document, err := exact.GetDocumentWithOptions(t.Context(), accepted.DocumentID, client.DocumentOptions{IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, json.Number("1234567890123456789"), document.Metadata["order_id"])
	assert.Equal(t, json.Number("0.12345678901234567891"), document.Metadata["amount"])
	assert.Equal(t, json.Number("10.50"), document.Metadata["price"])
	assert.Equal(t, json.Number("9007199254740993"), document.Metadata["nested"].(map[string]any)["id"])
	assert.Equal(t, []any{json.Number("12345678901234567890.5")}, document.Metadata["list"])

	page, err := exact.ListDocuments(t.Context(), client.ListOptions{IncludeMetadata: true})
	require.NoError(t, err)
	require.Len(t, page.Documents, 1)
	assert.Equal(t, json.Number("1234567890123456789"), page.Documents[0].Metadata["order_id"])

	rounded, err := plain.GetDocumentWithOptions(t.Context(), accepted.DocumentID, client.DocumentOptions{IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, float64(1234567890123456768), rounded.Metadata["order_id"])
	assert.Equal(t, 10.5, rounded.Metadata["price"])
}
