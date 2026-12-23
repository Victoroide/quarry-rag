package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

type validationAcceptStore struct {
	domain.ChunkStore
	accepted []domain.AcceptRequest
}

func (s *validationAcceptStore) AcceptDocument(_ context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	s.accepted = append(s.accepted, req)
	return domain.AcceptResult{DocumentID: req.Document.ID, Outcome: domain.AcceptAccepted}, nil
}

func validationJSONRequest(t *testing.T, path, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func validationQueryHandler(maxChunks int) http.HandlerFunc {
	cfg := &config.Config{MaxChunksPerQuery: maxChunks, BedrockFallbackModel: "fallback"}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(llm.NewFakeConverser())
	return QueryHandler(retriever.NewRetriever(memory.NewFakeVectorStore(), embedder.NewFakeEmbedder(256), 0.7, 10), amb, cfg, nil)
}

func TestQueryRejectsUnknownField(t *testing.T) {
	for _, field := range []string{"allowed_document_id", "allowedDocumentIds"} {
		t.Run(field, func(t *testing.T) {
			rec := httptest.NewRecorder()
			validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", `{"query":"archive","`+field+`":[]}`))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var apiErr APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
			require.Equal(t, `unknown field "`+field+`"`, apiErr.Message)
		})
	}
}

func TestQueryRejectsDuplicateKeys(t *testing.T) {
	for _, body := range []string{
		`{"query":"archive","allowed_document_ids":[],"allowed_document_ids":null}`,
		`{"query":"archive","allowed_document_ids":[],"allowed_document_\u0069ds":null}`,
		`{"query":"archive","query":"private"}`,
	} {
		rec := httptest.NewRecorder()
		validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", body))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var apiErr APIError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
		require.Contains(t, apiErr.Message, "duplicate field")
		if strings.Contains(body, "allowed_document") {
			require.Equal(t, `duplicate field "allowed_document_ids"`, apiErr.Message)
		}
	}
}

func TestQueryRejectsFoldedDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name, body, secondKey string
	}{
		{"ascii", `{"query":"archive","allowed_document_ids":["aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"],"ALLOWED_DOCUMENT_IDS":null}`, "ALLOWED_DOCUMENT_IDS"},
		{"long_s", `{"query":"archive","allowed_document_ids":["aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"],"allowed_document_idſ":null}`, "allowed_document_idſ"},
		{"kelvin", `{"query":"archive","max_chunks":2,"max_chunKs":3}`, "max_chunKs"},
		{"kelvin_first", `{"query":"archive","max_chunKs":2,"max_chunks":3}`, "max_chunks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", tc.body))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var apiErr APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
			require.Equal(t, "validation", apiErr.Error)
			require.Equal(t, `duplicate field "`+tc.secondKey+`"`, apiErr.Message)
		})
	}
}

func TestQueryAcceptsSingleFoldedKey(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		topK       int
	}{
		{"ascii", `{"QUERY":"archive","MODE":"global","MAX_CHUNKS":2}`, 2},
		{"uppercase_allowlist", `{"query":"archive","mode":"global","ALLOWED_DOCUMENT_IDS":[]}`, 0},
		{"long_s", `{"query":"archive","mode":"global","allowed_document_idſ":[]}`, 0},
		{"kelvin", `{"query":"archive","mode":"global","max_chunKs":2}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &validationVectorStore{}
			cfg := &config.Config{MaxChunksPerQuery: 3}
			h := QueryHandler(retriever.NewRetriever(store, embedder.NewFakeEmbedder(256), 0.7, 10), nil, cfg, nil)
			rec := httptest.NewRecorder()
			h(rec, validationJSONRequest(t, "/query", tc.body))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.topK, store.topK)
		})
	}
}

func TestIngestRejectsUnknownField(t *testing.T) {
	for _, body := range []string{
		`{"content":"document text","doc_typ":"report"}`,
		`{"content":"document text","metadata":{"nested":[{"x":1}]},"extra":true}`,
	} {
		store := &validationAcceptStore{}
		rec := httptest.NewRecorder()
		IngestHandler(nil, store, nil, 1<<20)(rec, validationJSONRequest(t, "/ingest", body))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, store.accepted)
	}
}

func TestDocTypeValidation(t *testing.T) {
	for _, tc := range []struct {
		name, label, normalized string
		status                  int
	}{
		{"too_long", strings.Repeat("x", 129), "", 400},
		{"format", "a\u202eb", "", 400},
		{"control", "a\nb", "", 400},
		{"nul", "a\x00b", "", 400},
		{"normalized", "  cafe\u0301  ", "café", 202},
		{"boundary", strings.Repeat("é", 64), strings.Repeat("é", 64), 202},
		{"multibyte_too_long", strings.Repeat("é", 65), "", 400},
		{"empty", "  ", "", 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, upload := range []bool{false, true} {
				store := &validationAcceptStore{}
				var r *http.Request
				if upload {
					r = validationMultipartRequest(t, map[string]string{"doc_type": tc.label})
				} else {
					body, err := json.Marshal(IngestRequest{Content: "document text", DocType: tc.label})
					require.NoError(t, err)
					r = validationJSONRequest(t, "/ingest", string(body))
				}
				rec := httptest.NewRecorder()
				validationIngestHandler(store)(rec, r)
				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				if tc.status == 202 {
					require.Len(t, store.accepted, 1)
					require.Equal(t, tc.normalized, store.accepted[0].DocType)
				} else {
					require.Empty(t, store.accepted)
				}
			}
			body, err := json.Marshal(QueryRequest{Query: "archive", FilterDocType: tc.label, AllowedDocumentIDs: []string{}})
			require.NoError(t, err)
			rec := httptest.NewRecorder()
			validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", string(body)))
			want := tc.status
			if want == 202 {
				want = 200
			}
			require.Equal(t, want, rec.Code, rec.Body.String())
		})
	}
}

func TestCollectionValidation(t *testing.T) {
	for _, tc := range []struct {
		name, label, normalized, message string
	}{
		{name: "too_long", label: strings.Repeat("x", 129), message: "collection exceeds maximum length of 128 bytes"},
		{name: "multibyte_too_long", label: strings.Repeat("é", 65), message: "collection exceeds maximum length of 128 bytes"},
		{name: "control", label: "a\nb", message: "collection must not contain control or format characters"},
		{name: "format", label: "a\u202eb", message: "collection must not contain control or format characters"},
		{name: "nul", label: "a\x00b", message: "collection must not contain control or format characters"},
		{name: "normalized", label: "  cafe\u0301  ", normalized: "café"},
		{name: "boundary", label: strings.Repeat("é", 64), normalized: strings.Repeat("é", 64)},
		{name: "default", label: "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, upload := range []bool{false, true} {
				store := &validationAcceptStore{}
				var r *http.Request
				if upload {
					r = validationMultipartRequest(t, map[string]string{"collection": tc.label})
				} else {
					body, err := json.Marshal(map[string]string{"content": "document text", "collection": tc.label})
					require.NoError(t, err)
					r = validationJSONRequest(t, "/ingest", string(body))
				}
				rec := httptest.NewRecorder()
				validationIngestHandler(store)(rec, r)
				if tc.message != "" {
					require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					var apiErr APIError
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
					require.Equal(t, APIError{Error: "validation", Message: tc.message}, apiErr)
					require.Empty(t, store.accepted)
					continue
				}
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				require.Len(t, store.accepted, 1)
				require.Equal(t, tc.normalized, store.accepted[0].Collection)
			}
		})
	}
}

func TestDocTypeValidationMessages(t *testing.T) {
	for _, tc := range []struct{ value, message string }{
		{strings.Repeat("x", 129), "document type exceeds maximum length of 128 bytes"},
		{"a\x00b", "document type must not contain control or format characters"},
		{"a\u202eb", "document type must not contain control or format characters"},
	} {
		_, apiErr := validateDocType(tc.value)
		require.Equal(t, &APIError{Error: "validation", Message: tc.message}, apiErr)
	}
}

func TestMetadataLimits(t *testing.T) {
	depthEight := `{"value":` + strings.Repeat(`[`, 7) + `"x"` + strings.Repeat(`]`, 7) + `}`
	depthNine := `{"value":` + strings.Repeat(`[`, 8) + `"x"` + strings.Repeat(`]`, 8) + `}`
	for _, tc := range []struct {
		name, metadata string
		status         int
	}{
		{"at_byte_limit", `{"v":"` + strings.Repeat("x", 65528) + `"}`, 202},
		{"over_byte_limit", `{"v":"` + strings.Repeat("x", 65529) + `"}`, 400},
		{"escaped_over_limit", `{"v":"` + strings.Repeat(`<`, 10922) + `"}`, 400},
		{"at_depth_limit", depthEight, 202},
		{"over_depth_limit", depthNine, 400},
		{"nul_key", `{"a\u0000":"x"}`, 400},
		{"nul_value", `{"nested":[{"value":"a\u0000b"}]}`, 400},
		{"arbitrary_keys", `{"content":{"query":[1,true,null]},"other":"ok"}`, 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, validationJSONRequest(t, "/ingest", `{"content":"text","metadata":`+tc.metadata+`}`))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == 400 {
				require.Empty(t, store.accepted)
			} else {
				require.Len(t, store.accepted, 1)
			}
		})
	}
}

func TestMultipartCollectionSource(t *testing.T) {
	for _, tc := range []struct {
		name, collection string
		values           []string
		status           int
	}{
		{"body", "body", []string{"body"}, http.StatusAccepted},
		{"absent", "", nil, http.StatusAccepted},
		{"repeated", "", []string{"first", "second"}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			file, err := mw.CreateFormFile("file", "report.pdf")
			require.NoError(t, err)
			_, err = file.Write([]byte("%PDF-1.4\nuploaded bytes"))
			require.NoError(t, err)
			for _, value := range tc.values {
				require.NoError(t, mw.WriteField("collection", value))
			}
			require.NoError(t, mw.Close())
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
			r.Header.Set("Content-Type", mw.FormDataContentType())
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, r)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusBadRequest {
				require.JSONEq(t, `{"error":"validation","message":"collection must be supplied at most once"}`, rec.Body.String())
				require.Empty(t, store.accepted)
				return
			}
			require.Len(t, store.accepted, 1)
			require.Equal(t, tc.collection, store.accepted[0].Collection)
		})
	}
}

// multipartParts builds an upload whose parts are written in the given order, so
// a field can appear more than once.
func multipartParts(t *testing.T, target string, parts [][2]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, part := range parts {
		if part[0] == "file" {
			file, err := mw.CreateFormFile("file", part[1])
			require.NoError(t, err)
			_, err = file.Write([]byte("%PDF-1.4\nuploaded bytes"))
			require.NoError(t, err)
			continue
		}
		require.NoError(t, mw.WriteField(part[0], part[1]))
	}
	require.NoError(t, mw.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestMultipartFieldsComeOnlyFromTheBody(t *testing.T) {
	const bodyID, queryID = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	file := [2]string{"file", "report.pdf"}
	for _, tc := range []struct {
		name, target string
		parts        [][2]string
		status       int
		message      string
		documentID   string
		supplied     bool
		docType      string
	}{
		{name: "query id with body id", target: "/ingest?document_id=" + queryID, parts: [][2]string{file, {"document_id", bodyID}},
			status: http.StatusBadRequest, message: "document_id must be sent as a form field"},
		{name: "query id without body id", target: "/ingest?document_id=" + queryID, parts: [][2]string{file},
			status: http.StatusBadRequest, message: "document_id must be sent as a form field"},
		{name: "empty query id with body id", target: "/ingest?document_id=", parts: [][2]string{file, {"document_id", bodyID}},
			status: http.StatusBadRequest, message: "document_id must be sent as a form field"},
		{name: "query type with body type", target: "/ingest?doc_type=invoice", parts: [][2]string{file, {"doc_type", "report"}},
			status: http.StatusBadRequest, message: "doc_type must be sent as a form field"},
		{name: "query type without body type", target: "/ingest?doc_type=invoice", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "doc_type must be sent as a form field"},
		{name: "empty query type", target: "/ingest?doc_type=", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "doc_type must be sent as a form field"},
		{name: "query collection", target: "/ingest?collection=team", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "collection must be sent as a form field"},
		{name: "query metadata", target: "/ingest?metadata=%7B%7D", parts: [][2]string{file, {"metadata", "{}"}},
			status: http.StatusBadRequest, message: "metadata must be sent as a form field"},
		{name: "query name without a value", target: "/ingest?collection", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "collection must be sent as a form field"},
		{name: "escaped query name", target: "/ingest?doc%5Ftype=invoice", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "doc_type must be sent as a form field"},
		{name: "repeated query name", target: "/ingest?doc_type=a&doc_type=b", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "doc_type must be sent as a form field"},
		{name: "first listed query name wins", target: "/ingest?metadata=%7B%7D&document_id=" + queryID, parts: [][2]string{file},
			status: http.StatusBadRequest, message: "document_id must be sent as a form field"},
		{name: "unrelated query parameter", target: "/ingest?trace=1&doc_type_hint=invoice", parts: [][2]string{file, {"doc_type", "report"}},
			status: http.StatusAccepted, docType: "report"},
		{name: "query name in another case", target: "/ingest?Doc_Type=invoice", parts: [][2]string{file},
			status: http.StatusAccepted},
		{name: "repeated document_id", target: "/ingest", parts: [][2]string{file, {"document_id", bodyID}, {"document_id", queryID}},
			status: http.StatusBadRequest, message: "document_id must be supplied at most once"},
		{name: "repeated doc_type", target: "/ingest", parts: [][2]string{file, {"doc_type", "a"}, {"doc_type", "b"}},
			status: http.StatusBadRequest, message: "doc_type must be supplied at most once"},
		{name: "repeated metadata", target: "/ingest", parts: [][2]string{file, {"metadata", "{}"}, {"metadata", "{}"}},
			status: http.StatusBadRequest, message: "metadata must be supplied at most once"},
		{name: "repeated collection", target: "/ingest", parts: [][2]string{file, {"collection", "a"}, {"collection", "b"}},
			status: http.StatusBadRequest, message: "collection must be supplied at most once"},
		{name: "repeated file", target: "/ingest", parts: [][2]string{file, {"file", "second.pdf"}},
			status: http.StatusBadRequest, message: "file field must be supplied exactly once"},
		{name: "unparseable query escape", target: "/ingest?doc_type=%zz", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "invalid query parameters"},
		{name: "unparseable query separator", target: "/ingest?a=1;b=2", parts: [][2]string{file},
			status: http.StatusBadRequest, message: "invalid query parameters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, multipartParts(t, tc.target, tc.parts))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusBadRequest {
				require.JSONEq(t, `{"error":"validation","message":"`+tc.message+`"}`, rec.Body.String())
				require.Empty(t, store.accepted)
				return
			}
			require.Len(t, store.accepted, 1)
			accepted := store.accepted[0]
			require.Equal(t, tc.supplied, accepted.CallerSupplied)
			require.Equal(t, tc.docType, accepted.DocType)
			if tc.supplied {
				require.Equal(t, domain.DocumentID(tc.documentID), accepted.Document.ID)
			} else {
				require.NotEqual(t, domain.DocumentID(queryID), accepted.Document.ID, "a generated ID, not the query value")
			}
		})
	}
}

func TestMultipartLabelsRequireUTF8(t *testing.T) {
	for _, tc := range []struct {
		field, message string
	}{
		{"collection", "collection must be valid UTF-8"},
		{"doc_type", "document type must be valid UTF-8"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, validationMultipartRequest(t, map[string]string{tc.field: "a\xffb"}))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var apiErr APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
			require.Equal(t, APIError{Error: "validation", Message: tc.message}, apiErr)
			require.Empty(t, store.accepted)
		})
	}
}

func validationMultipartRequest(t *testing.T, fields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	file, err := mw.CreateFormFile("file", "report.pdf")
	require.NoError(t, err)
	_, err = file.Write([]byte("%PDF-1.4\nuploaded bytes"))
	require.NoError(t, err)
	for key, value := range fields {
		require.NoError(t, mw.WriteField(key, value))
	}
	require.NoError(t, mw.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func validationIngestHandler(store *validationAcceptStore) http.HandlerFunc {
	return IngestHandler(nil, store, nil, 1<<20, WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) {
		return "document text", nil
	}))
}

func TestMultipartMetadataField(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		status         int
	}{
		{"object", `{"author":"operator","nested":{"values":[1,true]},"source_file":"forged"}`, 202},
		{"malformed", `{"author":`, 400},
		{"array", `[]`, 400},
		{"null", `null`, 400},
		{"empty", ``, 400},
		{"trailing", `{} {}`, 400},
		{"duplicate", `{"author":"a","author":"b"}`, 400},
		{"nul", `{"nested":["a\u0000b"]}`, 400},
		{"nul_source_file", `{"source_file":"a\u0000b"}`, 400},
		{"over_size", `{"v":"` + strings.Repeat("x", 65529) + `"}`, 400},
		{"over_depth", `{"v":` + strings.Repeat(`[`, 8) + `0` + strings.Repeat(`]`, 8) + `}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, validationMultipartRequest(t, map[string]string{"metadata": tc.metadata}))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == 400 {
				require.Empty(t, store.accepted)
				return
			}
			require.Len(t, store.accepted, 1)
			require.Equal(t, "operator", store.accepted[0].Document.Metadata["author"])
			require.Equal(t, "report.pdf", store.accepted[0].Document.Metadata["source_file"])
			require.Equal(t, map[string]any{"values": []any{json.Number("1"), true}}, store.accepted[0].Document.Metadata["nested"])
		})
	}
}

func TestMultipartContentTypeIsCaseInsensitive(t *testing.T) {
	store := &validationAcceptStore{}
	r := validationMultipartRequest(t, nil)
	r.Header.Set("Content-Type", strings.Replace(r.Header.Get("Content-Type"), "multipart/form-data", "Multipart/Form-Data", 1))
	rec := httptest.NewRecorder()
	validationIngestHandler(store)(rec, r)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, store.accepted, 1)
}

type validationVectorStore struct {
	domain.VectorStore
	topK   int
	filter domain.VectorFilter
}

func (s *validationVectorStore) QueryFiltered(_ context.Context, _ []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.topK, s.filter = topK, filter
	return nil, nil
}

func TestMaxChunksIsClamped(t *testing.T) {
	for _, tc := range []struct{ requested, configured, want int }{
		{0, 3, 3}, {2, 3, 2}, {10, 3, 3}, {100, 1, 1},
	} {
		store := &validationVectorStore{}
		cfg := &config.Config{MaxChunksPerQuery: tc.configured}
		h := QueryHandler(retriever.NewRetriever(store, embedder.NewFakeEmbedder(256), 0.7, 10), nil, cfg, nil)
		body, err := json.Marshal(QueryRequest{Query: "archive", Mode: "global", MaxChunks: tc.requested, FilterDocType: " cafe\u0301 "})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		h(rec, validationJSONRequest(t, "/query", string(body)))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, tc.want, store.topK)
		require.Equal(t, "café", store.filter.DocType)
	}
}

func TestQueryRejectsMaxChunksOutOfRange(t *testing.T) {
	for _, body := range []string{
		`{"query":"archive","max_chunks":-1}`,
		`{"query":"archive","max_chunks":101}`,
	} {
		t.Run("reject/"+body, func(t *testing.T) {
			rec := httptest.NewRecorder()
			validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", body))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var apiErr APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
			require.Equal(t, APIError{Error: "validation", Message: "max_chunks must be between 0 and 100"}, apiErr)
		})
	}
	for _, body := range []string{
		`{"query":"archive","max_chunks":0}`,
		`{"query":"archive","max_chunks":100}`,
	} {
		t.Run("accept/"+body, func(t *testing.T) {
			rec := httptest.NewRecorder()
			validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", body))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}

func TestStrictJSONBodyLimitsAndSyntax(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"query":"archive"} `, 200},
		{`{"query":"archive"} {}`, 400},
		{`{"query":"archive"} garbage`, 400},
		{`{"query":"archive","allowed_document_ids":[}`, 400},
		{`{"query":"archive"` + strings.Repeat(" ", 1<<20), 413},
		{`{"query":"archive","unknown":true}` + strings.Repeat(" ", 1<<20), 413},
	} {
		rec := httptest.NewRecorder()
		validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", tc.body))
		require.Equal(t, tc.want, rec.Code, rec.Body.String())
	}
	rec := httptest.NewRecorder()
	body, err := json.Marshal(QueryRequest{Query: strings.Repeat("é", 5001)})
	require.NoError(t, err)
	validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", string(body)))
	require.Equal(t, 400, rec.Code)
	require.Contains(t, rec.Body.String(), "10000 bytes")
}
