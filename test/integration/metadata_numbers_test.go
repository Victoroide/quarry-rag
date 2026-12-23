package integration

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

// numberCases give the number as it is sent and as PostgreSQL prints it: it
// keeps every digit and the scale, writes no exponent and has no negative zero.
var numberCases = []struct{ sent, stored string }{
	{"1234567890123456789", "1234567890123456789"},
	{"-1234567890123456789", "-1234567890123456789"},
	{"0.12345678901234567891", "0.12345678901234567891"},
	{"1.0", "1.0"},
	{"1.50", "1.50"},
	{"1E5", "100000"},
	{"1.5e-3", "0.0015"},
	{"-0", "0"},
	{"42", "42"},
	{"2.5", "2.5"},
}

func TestMetadataNumbersKeepTheirDigitsInPostgreSQL(t *testing.T) {
	c := durableDatabase(t)
	submitJSON := func(content, metadata string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(`{"content":"`+content+`","metadata":`+metadata+`}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.IngestHandler(nil, c, nil, 1<<20)(rec, req)
		return rec
	}
	submitFile := func(content, metadata string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("file", "numbers.txt")
		require.NoError(t, err)
		_, err = file.Write([]byte(content))
		require.NoError(t, err)
		require.NoError(t, form.WriteField("metadata", metadata))
		require.NoError(t, form.Close())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		rec := httptest.NewRecorder()
		handler.IngestHandler(nil, c, nil, 1<<20)(rec, req)
		return rec
	}
	idOf := func(rec *httptest.ResponseRecorder) string {
		t.Helper()
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var response handler.IngestResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		return response.DocumentID
	}
	stored := func(id string) string {
		t.Helper()
		var text string
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT metadata::text FROM documents WHERE id=$1`, id).Scan(&text))
		return text
	}

	var documents []string
	for i, route := range []func(content, metadata string) *httptest.ResponseRecorder{submitJSON, submitFile} {
		for j, tc := range numberCases {
			content := "number case " + string(rune('a'+i)) + string(rune('a'+j))
			id := idOf(route(content, `{"n":`+tc.sent+`,"list":[`+tc.sent+`]}`))
			documents = append(documents, id)
			require.Contains(t, stored(id), `"n": `+tc.stored+`,`, "sent %s through route %d", tc.sent, i)
			require.Contains(t, stored(id), `"list": [`+tc.stored+`]`)
		}
		id := idOf(route("issue numbers "+string(rune('a'+i)), `{"order_id":1234567890123456789,"amount":0.12345678901234567891}`))
		documents = append(documents, id)
		require.Contains(t, stored(id), `"order_id": 1234567890123456789`)
		require.Contains(t, stored(id), `"amount": 0.12345678901234567891`)
	}

	// A number outside the range of a 64-bit floating point value is refused,
	// and so is one that PostgreSQL cannot keep.
	for i, number := range []string{"1e400", "-1e400", "0." + strings.Repeat("1", 16384), "1e-17000"} {
		content := "refused number " + string(rune('a'+i))
		require.Equal(t, http.StatusBadRequest, submitJSON(content, `{"n":`+number+`}`).Code, "json %d", i)
		require.Equal(t, http.StatusBadRequest, submitFile(content, `{"n":`+number+`}`).Code, "form %d", i)
	}

	// The status and the list send the stored text as it is, and a document
	// that a worker has processed keeps it.
	v := memory.NewFakeVectorStore()
	w := durableWorker(c, v, embedder.NewFakeEmbedder(256))
	w.Start(t.Context())
	defer w.Shutdown()
	for _, id := range documents {
		durableStatus(t, c, id, "completed")
	}
	router := incarnationRouter(c)
	for _, id := range documents {
		rec := incarnationRead(t, router, "/documents/"+id+"?include_metadata=true", "incarnation-reader")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var summary struct{ Metadata json.RawMessage }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &summary))
		var want struct{ Metadata string }
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT metadata::text FROM documents WHERE id=$1`, id).Scan(&want.Metadata))
		require.JSONEq(t, want.Metadata, string(summary.Metadata))
		require.Equal(t, normalizedNumbers(t, want.Metadata), normalizedNumbers(t, string(summary.Metadata)))
	}
	rec := incarnationRead(t, router, "/documents?include_metadata=true&limit=100", "incarnation-reader")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"order_id":1234567890123456789`)
	require.Contains(t, rec.Body.String(), `"amount":0.12345678901234567891`)
	doc, err := c.GetDocument(t.Context(), domain.DocumentID(documents[0]))
	require.NoError(t, err)
	require.Equal(t, json.Number("1234567890123456789"), doc.Metadata["n"])
}

// normalizedNumbers reduces a JSON text to its numbers as written, so that two
// texts that differ only in spacing compare equal while a rounded digit does not.
func normalizedNumbers(t *testing.T, text string) string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	require.NoError(t, decoder.Decode(&value))
	out, err := json.Marshal(value)
	require.NoError(t, err)
	return string(out)
}

func TestRepeatedUploadKeepsTheMetadataOfTheFirstOne(t *testing.T) {
	c := durableDatabase(t)
	submit := func(metadata string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(`{"content":"one document","metadata":`+metadata+`}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.IngestHandler(nil, c, nil, 1<<20)(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var response handler.IngestResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		return response.DocumentID
	}
	first := submit(`{"order_id":1234567890123456800}`)
	// A document stored before the digits were kept has the rounded value. A
	// repeat with the exact digits resolves to it and does not change it.
	second := submit(`{"order_id":1234567890123456789}`)
	require.Equal(t, first, second)
	var text string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT metadata::text FROM documents WHERE id=$1`, first).Scan(&text))
	require.Contains(t, text, `"order_id": 1234567890123456800`)
	var count int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM documents`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestClaimedJobKeepsTheDigitsOfMetadataNumbers(t *testing.T) {
	c := durableDatabase(t)
	rec := durableSubmit(t, nil, c, `{"content":"claimed document","metadata":{"order_id":1234567890123456789,"amount":0.12345678901234567891}}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	job, err := c.ClaimJob(t.Context(), "numbers", time.Minute, 3)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, json.Number("1234567890123456789"), job.Document.Metadata["order_id"])
	require.Equal(t, json.Number("0.12345678901234567891"), job.Document.Metadata["amount"])
}
