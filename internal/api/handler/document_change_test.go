package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	changedDocument    = "10000000-0000-4000-8000-000000000004"
	changedIncarnation = "20000000-0000-4000-8000-000000000005"
)

// changeStore records the change that reaches the store, and answers it.
type changeStore struct {
	domain.ChunkStore
	changes []domain.DocumentMetadataChange
	id      domain.DocumentID
	result  domain.ChangedDocumentMetadata
	err     error
}

func (s *changeStore) ChangeDocumentMetadata(_ context.Context, id domain.DocumentID, change domain.DocumentMetadataChange) (domain.ChangedDocumentMetadata, error) {
	s.id, s.changes = id, append(s.changes, change)
	return s.result, s.err
}

func changeRequest(ctx context.Context, id, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/documents/"+id, strings.NewReader(body))
	req.SetPathValue("doc_id", id)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func changeDocument(cs domain.ChunkStore, req *http.Request, opts ...DocumentChangeOption) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	ChangeDocumentHandler(cs, opts...)(rec, req)
	return rec
}

// quotedNames returns count names as the elements of a JSON list.
func quotedNames(count int) string {
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf(`"%s_%d"`, privateKey, i)
	}
	return strings.Join(names, ",")
}

func TestDocumentChangeRequests(t *testing.T) {
	longName := strings.Repeat("n", 5000)
	for _, tc := range []struct {
		name, body string
		set        map[string]any
		remove     []string
		refusal    string
	}{
		{name: "both lists", body: `{"set_metadata":{"a":"x"},"remove_metadata":["b","c"]}`, set: map[string]any{"a": "x"}, remove: []string{"b", "c"}},
		{name: "null list", body: `{"set_metadata":{"a":null},"remove_metadata":null}`, set: map[string]any{"a": nil}},
		{name: "null object", body: `{"set_metadata":null,"remove_metadata":["b"]}`, remove: []string{"b"}},
		{name: "empty object beside a list", body: `{"set_metadata":{},"remove_metadata":["b"]}`, set: map[string]any{}, remove: []string{"b"}},
		{name: "empty name", body: `{"remove_metadata":[""]}`, remove: []string{""}},
		{name: "long name and text", body: `{"remove_metadata":["` + longName + `"],"set_metadata":{"a":"` + longName + `"}}`, set: map[string]any{"a": longName}, remove: []string{longName}},
		{name: "escaped name", body: `{"remove_metadata":["\u00e9\ud83d\ude00"]}`, remove: []string{"é😀"}},
		{name: "digits", body: `{"set_metadata":{"n":1234567890123456789012345678.10}}`, set: map[string]any{"n": json.Number("1234567890123456789012345678.10")}},
		{name: "8 levels", body: `{"set_metadata":{"a":` + strings.Repeat("[", 7) + strings.Repeat("]", 7) + `}}`},
		{name: "100 names", body: `{"remove_metadata":[` + quotedNames(100) + `]}`},
		{name: "another case is another field", body: `{"set_metadata":{"Doc_Type":"x"}}`, set: map[string]any{"Doc_Type": "x"}},

		{name: "nothing", body: `{}`, refusal: "set_metadata or remove_metadata must name at least one field"},
		{name: "both null", body: `{"set_metadata":null,"remove_metadata":null}`, refusal: "set_metadata or remove_metadata must name at least one field"},
		{name: "empty object", body: `{"set_metadata":{}}`, refusal: "set_metadata or remove_metadata must name at least one field"},
		{name: "empty list", body: `{"set_metadata":{"a":1},"remove_metadata":[]}`, refusal: "remove_metadata must have 1 to 100 names; leave it out to remove nothing"},
		{name: "101 names", body: `{"remove_metadata":[` + quotedNames(101) + `]}`, refusal: "remove_metadata must have 1 to 100 names; leave it out to remove nothing"},
		{name: "unknown field", body: `{"metadata":{"a":1}}`, refusal: "unknown field \"metadata\""},
		{name: "field twice", body: `{"set_metadata":{"a":1},"set_metadata":{"b":1}}`, refusal: "duplicate field \"set_metadata\""},
		{name: "no object", body: `["` + privateKey + `"]`, refusal: "invalid JSON body"},
		{name: "list to set", body: `{"set_metadata":["` + privateKey + `"]}`, refusal: "set_metadata must be an object"},
		{name: "object to remove", body: `{"remove_metadata":{"` + privateKey + `":1}}`, refusal: "remove_metadata must be an array of strings"},
		{name: "text to remove", body: `{"remove_metadata":"` + privateKey + `"}`, refusal: "remove_metadata must be an array of strings"},
		{name: "null name", body: `{"remove_metadata":["` + privateKey + `",null]}`, refusal: "remove_metadata must be an array of strings"},
		{name: "number as name", body: `{"remove_metadata":[1]}`, refusal: "remove_metadata must be an array of strings"},
		{name: "same field", body: `{"set_metadata":{"` + privateKey + `":1},"remove_metadata":["` + privateKey + `"]}`, refusal: "set_metadata and remove_metadata must not name the same field"},
		{name: "set doc_type", body: `{"set_metadata":{"doc_type":"` + privateValue + `"}}`, refusal: "set_metadata must not name doc_type or source_file, which the service sets"},
		{name: "set source_file", body: `{"set_metadata":{"source_file":"` + privateValue + `"}}`, refusal: "set_metadata must not name doc_type or source_file, which the service sets"},
		{name: "remove doc_type", body: `{"remove_metadata":["a","doc_type"]}`, refusal: "remove_metadata must not name doc_type or source_file, which the service sets"},
		{name: "remove source_file", body: `{"remove_metadata":["source_file"]}`, refusal: "remove_metadata must not name doc_type or source_file, which the service sets"},
		{name: "NUL in a name to remove", body: `{"remove_metadata":["` + privateKey + `\u0000"]}`, refusal: "remove_metadata must not contain NUL characters"},
		{name: "NUL in a name to set", body: `{"set_metadata":{"` + privateKey + `\u0000":1}}`, refusal: "set_metadata must not contain NUL characters"},
		{name: "NUL in a value", body: `{"set_metadata":{"a":["` + privateValue + `\u0000"]}}`, refusal: "set_metadata must not contain NUL characters"},
		{name: "name that is not UTF-8", body: "{\"remove_metadata\":[\"" + privateKey + "\xff\"]}", refusal: "remove_metadata must be valid UTF-8"},
		{name: "value that is not UTF-8", body: "{\"set_metadata\":{\"a\":\"" + privateValue + "\xff\"}}", refusal: "set_metadata must be valid UTF-8"},
		{name: "9 levels", body: `{"set_metadata":{"a":` + strings.Repeat("[", 8) + strings.Repeat("]", 8) + `}}`, refusal: "set_metadata exceeds maximum nesting depth of 8"},
		{name: "exponent", body: `{"set_metadata":{"a":1e-1000001}}`, refusal: "set_metadata number has an exponent beyond -1000000 or 1000000"},
		{name: "precision", body: `{"set_metadata":{"a":1e-16384}}`, refusal: "set_metadata number has more than 16383 digits after the decimal point"},
		{name: "size", body: `{"set_metadata":{"a":"` + strings.Repeat("x", maxMetadataBytes) + `"}}`, refusal: setMetadataTooLarge},
		{name: "size as sent", body: `{"set_metadata":{"a":"` + strings.Repeat("x", maxRawMetadataBytes) + `"}}`, refusal: setMetadataTooLarge},
		{name: "names as sent", body: `{"remove_metadata":["` + strings.Repeat("x", maxRawMetadataBytes) + `"]}`, refusal: removeMetadataTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, _ := captureTelemetry(t)
			store := &changeStore{result: domain.ChangedDocumentMetadata{Metadata: json.RawMessage(`{}`), Written: true}}
			rec := changeDocument(store, changeRequest(t.Context(), changedDocument, tc.body))
			require.NotContains(t, logs.String(), "private")
			if tc.refusal != "" {
				require.Equal(t, http.StatusBadRequest, rec.Code)
				var body APIError
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, APIError{Error: "validation", Message: tc.refusal}, body)
				require.Empty(t, store.changes)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Len(t, store.changes, 1)
			if tc.set != nil || tc.remove != nil {
				require.Equal(t, tc.set, store.changes[0].Set)
				require.Equal(t, tc.remove, store.changes[0].Remove)
			}
		})
	}
	rec := changeDocument(&changeStore{}, changeRequest(t.Context(), changedDocument, `{"set_metadata":{"a":"`+strings.Repeat("x", changeBodyLimit)+`"}}`))
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

func TestDocumentChangeAnswer(t *testing.T) {
	logs, _ := captureTelemetry(t)
	store := &changeStore{result: domain.ChangedDocumentMetadata{Incarnation: changedIncarnation, Written: true,
		Metadata: json.RawMessage(`{"doc_type": "contract", "` + privateKey + `": "` + privateValue + `", "n": 1234567890123456789012345678.10}`)}}
	req := changeRequest(t.Context(), strings.ToUpper(changedDocument), `{"set_metadata":{"`+privateKey+`":"`+privateValue+`"},"remove_metadata":["a","b"]}`)
	req.Header.Set(incarnationHeaderName, strings.ToUpper(changedIncarnation))
	rec := changeDocument(store, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, `{"document_id":"`+changedDocument+`","incarnation":"`+changedIncarnation+`","metadata":{"doc_type":"contract","`+
		privateKey+`":"`+privateValue+`","n":1234567890123456789012345678.10}}`+"\n", rec.Body.String())
	require.Equal(t, domain.DocumentID(changedDocument), store.id)
	require.Equal(t, changedIncarnation, store.changes[0].Incarnation)

	var line map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &line), logs.String())
	delete(line, "time")
	require.Equal(t, map[string]any{"level": "INFO", "msg": "document metadata changed", "document_id": changedDocument, "set": 1.0, "removed": 2.0}, line)

	logs.Reset()
	store.result.Written = false
	require.Equal(t, http.StatusOK, changeDocument(store, changeRequest(t.Context(), changedDocument, `{"remove_metadata":["a"]}`)).Code)
	require.Empty(t, logs.String(), "a request that changes nothing is not recorded as a change")
}

func TestDocumentChangeErrors(t *testing.T) {
	for _, tc := range []struct {
		err                 error
		status              int
		kind, message, wait string
	}{
		{domain.ErrDocumentNotFound, http.StatusNotFound, "not_found", "document not found", ""},
		{domain.ErrDeletionPreconditionFailed, http.StatusPreconditionFailed, "precondition", "document incarnation does not match the stored document", ""},
		{domain.ErrDocumentDeletionOpen, http.StatusConflict, "conflict", "document has an unfinished deletion", ""},
		{domain.ErrDocumentBusy, http.StatusServiceUnavailable, "busy", "document is in use by another operation; retry the same request", "5"},
		{domain.ErrWritersFrozen, http.StatusServiceUnavailable, "frozen", "document writes are paused for a vector migration", "30"},
		{domain.ErrGenerationMismatch, http.StatusServiceUnavailable, "unavailable", "document store unavailable", ""},
		{domain.ErrAuthzModeMismatch, http.StatusServiceUnavailable, "unavailable", "document store unavailable", ""},
		{errors.New("connection refused"), http.StatusServiceUnavailable, "unavailable", "document store unavailable", ""},
		{errChangedMetadataTooLarge, http.StatusBadRequest, "validation", "the metadata after set_metadata and remove_metadata exceeds maximum size of 65536 bytes", ""},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			rec := changeDocument(&changeStore{err: fmt.Errorf("change: %w", tc.err)}, changeRequest(t.Context(), changedDocument, `{"set_metadata":{"a":1}}`))
			require.Equal(t, tc.status, rec.Code)
			requireErrorBody(t, rec.Body.String(), tc.kind, tc.message)
			require.Equal(t, tc.wait, rec.Header().Get("Retry-After"))
		})
	}

	valid := `{"set_metadata":{"a":1}}`
	rec := changeDocument(probeOnlyStore{}, changeRequest(t.Context(), changedDocument, valid))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	requireErrorBody(t, rec.Body.String(), "unavailable", "metadata changes are unavailable")

	store := &changeStore{}
	rec = changeDocument(store, changeRequest(t.Context(), "not-an-id", valid))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	requireErrorBody(t, rec.Body.String(), "validation", "doc_id must be a valid UUID")
	for _, values := range [][]string{{""}, {"incarnation"}, {changedIncarnation, changedIncarnation}} {
		req := changeRequest(t.Context(), changedDocument, valid)
		req.Header[incarnationHeaderName] = values
		rec = changeDocument(store, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		requireErrorBody(t, rec.Body.String(), "validation", "X-Document-Incarnation must be exactly one canonical UUID")
	}
	for _, contentType := range []string{"", "text/plain", "application/merge-patch+json"} {
		req := changeRequest(t.Context(), changedDocument, valid)
		req.Header.Set("Content-Type", contentType)
		rec = changeDocument(store, req)
		require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
		requireErrorBody(t, rec.Body.String(), "validation", "Content-Type must be application/json")
	}
	require.Empty(t, store.changes)
}

func TestDocumentChangeSharesTheRoomOfIngestion(t *testing.T) {
	require.NoError(t, ingestValues.Acquire(t.Context(), maxIngestValueBytes))
	defer ingestValues.Release(maxIngestValueBytes)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	store := &changeStore{}
	rec := changeDocument(store, changeRequest(ctx, changedDocument, `{"set_metadata":{"a":1}}`))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "5", rec.Header().Get("Retry-After"))
	requireErrorBody(t, rec.Body.String(), "busy", "too many concurrent ingestion requests")
	require.Empty(t, store.changes)
}

type probeOnlyStore struct{ domain.ChunkStore }

func TestDocumentChangeIsRefusedWithGrants(t *testing.T) {
	store, audit := &changeStore{}, &auditMock{}
	principal := domain.Principal{TenantID: uuid.NewString(), ID: uuid.NewString()}
	ask := func(expires time.Time) *httptest.ResponseRecorder {
		ctx := middleware.ContextWithSubject(t.Context(), middleware.VerifiedSubject{Principal: principal, ExpiresAt: expires})
		return changeDocument(store, changeRequest(ctx, changedDocument, `{"set_metadata":{"`+privateKey+`":"`+privateValue+`"}}`), WithoutMetadataChanges(audit))
	}
	rec := ask(time.Now().Add(time.Hour))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	requirePrivate(t, rec)
	requireErrorBody(t, rec.Body.String(), "validation", "metadata changes are unavailable with AUTHZ_MODE=grants")
	require.Equal(t, []domain.SecurityAuditEvent{{TenantID: principal.TenantID, PrincipalID: principal.ID, Action: "ingest", Outcome: "deny",
		Reason: "metadata_change_unsupported", DocumentID: changedDocument}}, audit.events)

	require.Equal(t, http.StatusUnauthorized, ask(time.Now().Add(-time.Hour)).Code)
	require.Len(t, audit.events, 2)
	require.Equal(t, "credential_expired", audit.events[1].Reason)
	require.Empty(t, store.changes)
}
