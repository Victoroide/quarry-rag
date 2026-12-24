package handler

import (
	"context"
	"encoding/json"
	"errors"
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
	searchedYear = `"filter_metadata":[{"key":"year","op":"eq","value":2024}]`
	searchCursor = "8a3e792c-5df6-4b6e-a612-4f7db4959db2"
)

// findStore records the search that reaches the store, and answers it.
type findStore struct {
	domain.ChunkStore
	searches []domain.DocumentSearch
	found    domain.FoundDocuments
	find     func(context.Context) error
}

func (s *findStore) FindDocuments(ctx context.Context, search domain.DocumentSearch) (domain.FoundDocuments, error) {
	s.searches = append(s.searches, search)
	if s.find != nil {
		return domain.FoundDocuments{}, s.find(ctx)
	}
	return s.found, nil
}

func searchRequest(ctx context.Context, address, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func findDocuments(cs domain.ChunkStore, req *http.Request, opts ...DocumentSearchOption) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	FindDocumentsHandler(cs, time.Minute, opts...)(rec, req)
	return rec
}

func TestDocumentSearchReachesTheStore(t *testing.T) {
	year := []domain.MetadataCondition{{Key: "year", Op: domain.MetadataEqual, Value: json.Number("2024")}}
	for name, tc := range map[string]struct {
		body string
		want domain.DocumentSearch
	}{
		"conditions only": {`{` + searchedYear + `}`, domain.DocumentSearch{Conditions: year, Limit: 100}},
		"numbers only":    {`{` + searchedYear + `,"limit":0}`, domain.DocumentSearch{Conditions: year}},
		"null limit":      {`{` + searchedYear + `,"limit":null}`, domain.DocumentSearch{Conditions: year, Limit: 100}},
		"every field": {
			`{"collection":" contracts ","filter_doc_type":"report",` + searchedYear + `,"limit":7,"after":"` + strings.ToUpper(searchCursor) + `","include_metadata":true}`,
			domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: year, Limit: 7, After: searchCursor, IncludeMetadata: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &findStore{}
			rec := findDocuments(store, searchRequest(t.Context(), "/documents/search", tc.body))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body)
			require.Equal(t, []domain.DocumentSearch{tc.want}, store.searches)
		})
	}
}

func TestDocumentSearchAnswer(t *testing.T) {
	stored := domain.DocumentSummary{ID: searchCursor, Status: "completed", DocType: "report", Metadata: json.RawMessage(`{"year":2024.0}`), IndexVisibility: domain.VisibilityUnknown, PDFCoverage: "partial"}
	summary := `"document_id":"` + searchCursor + `","doc_type":"report","collection":"","status":"completed","chunk_count":0,"file_name":null,"file_type":null,"created_at":"0001-01-01T00:00:00Z","updated_at":"0001-01-01T00:00:00Z","completed_at":null`
	numbers := domain.FoundDocuments{Total: 3, NotCompleted: 2, Missing: []domain.MissingMetadata{{Key: "year", Documents: 12}}}
	const counted = `"total":3,"not_completed":2,"missing":[{"key":"year","documents":12}]`
	page := numbers
	page.Documents = []domain.DocumentSummary{stored}
	more := page
	more.More = true
	for name, tc := range map[string]struct {
		found        domain.FoundDocuments
		option, want string
	}{
		"numbers":   {numbers, `,"limit":0`, `{"documents":[],"count":0,` + counted + `,"next_after":null}`},
		"last page": {page, "", `{"documents":[{` + summary + `}],"count":1,` + counted + `,"next_after":null}`},
		"more":      {more, `,"include_metadata":false`, `{"documents":[{` + summary + `}],"count":1,` + counted + `,"next_after":"` + searchCursor + `"}`},
		"metadata":  {page, `,"include_metadata":true`, `{"documents":[{` + summary + `,"metadata":{"year":2024.0}}],"count":1,` + counted + `,"next_after":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			rec := findDocuments(&findStore{found: tc.found}, searchRequest(t.Context(), "/documents/search", `{`+searchedYear+tc.option+`}`))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			require.Equal(t, tc.want+"\n", rec.Body.String())
		})
	}
}

func TestDocumentSearchRefusals(t *testing.T) {
	store := &findStore{}
	for name, tc := range map[string]struct{ body, message string }{
		"no conditions":     {`{"collection":"contracts"}`, "filter_metadata is required"},
		"empty conditions":  {`{"filter_metadata":[]}`, conditionsRefusal},
		"null conditions":   {`{"filter_metadata":null}`, conditionsRefusal},
		"nine conditions":   {`{"filter_metadata":` + repeated(`{"key":"a","op":"eq","value":1}`, 9) + `}`, conditionsRefusal},
		"wrong operator":    {`{"filter_metadata":[{"key":"private","op":"ne","value":"secret"}]}`, opRefusal},
		"negative limit":    {`{` + searchedYear + `,"limit":-1}`, "limit must be between 0 and 100"},
		"large limit":       {`{` + searchedYear + `,"limit":101}`, "limit must be between 0 and 100"},
		"limit as text":     {`{` + searchedYear + `,"limit":"7"}`, "limit must be an integer"},
		"limit as fraction": {`{` + searchedYear + `,"limit":1.5}`, "limit must be an integer"},
		"cursor":            {`{` + searchedYear + `,"after":"7"}`, "after must be a valid UUID"},
		"unknown field":     {`{` + searchedYear + `,"query":"x"}`, `unknown field \"query\"`},
		"repeated field":    {`{` + searchedYear + `,"limit":1,"limit":2}`, `duplicate field \"limit\"`},
	} {
		t.Run(name, func(t *testing.T) {
			rec := findDocuments(store, searchRequest(t.Context(), "/documents/search", tc.body))
			require.Equal(t, http.StatusBadRequest, rec.Code)
			requireErrorBody(t, rec.Body.String(), "validation", tc.message)
		})
	}
	for _, label := range []string{"collection", "filter_doc_type"} {
		rec := findDocuments(store, searchRequest(t.Context(), "/documents/search", `{`+searchedYear+`,"`+label+`":"`+strings.Repeat("x", 300)+`"}`))
		require.Equal(t, http.StatusBadRequest, rec.Code, label)
	}
	rec := findDocuments(store, searchRequest(t.Context(), "/documents/search?limit=5", `{`+searchedYear+`}`))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	requireErrorBody(t, rec.Body.String(), "validation", "limit must be sent in the JSON body")
	rec = findDocuments(store, searchRequest(t.Context(), "/documents/search", `{`+searchedYear+`,"collection":"`+strings.Repeat("x", 1<<20)+`"}`))
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	req := searchRequest(t.Context(), "/documents/search", `{`+searchedYear+`}`)
	req.Header.Set("Content-Type", "text/plain")
	rec = findDocuments(store, req)
	require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	require.Empty(t, store.searches)

	rec = findDocuments(probeOnlyStore{}, searchRequest(t.Context(), "/documents/search", `{`+searchedYear+`}`))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	requireErrorBody(t, rec.Body.String(), "unavailable", "document search is unavailable")
}

func TestDocumentSearchFailures(t *testing.T) {
	rec := findDocuments(&findStore{find: func(context.Context) error { return errors.New("private detail") }}, searchRequest(t.Context(), "/documents/search", `{`+searchedYear+`}`))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	requireErrorBody(t, rec.Body.String(), "internal", "failed to search documents")

	// A search that waits for its turn ends with the time limit.
	waits := &findStore{find: func(ctx context.Context) error {
		if ends, limited := ctx.Deadline(); !limited || time.Until(ends) > time.Second {
			return errors.New("the search has no time limit of its own")
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	rec = httptest.NewRecorder()
	FindDocumentsHandler(waits, 20*time.Millisecond)(rec, searchRequest(t.Context(), "/documents/search", `{`+searchedYear+`}`))
	require.Equal(t, http.StatusGatewayTimeout, rec.Code)
	requireErrorBody(t, rec.Body.String(), "timeout", "document search timed out; add a collection or a type")
}

func TestDocumentSearchIsRefusedWithGrants(t *testing.T) {
	store, audit := &findStore{}, &auditMock{}
	principal := domain.Principal{TenantID: uuid.NewString(), ID: uuid.NewString()}
	ask := func(expires time.Time, body string) *httptest.ResponseRecorder {
		ctx := middleware.ContextWithSubject(t.Context(), middleware.VerifiedSubject{Principal: principal, ExpiresAt: expires})
		return findDocuments(store, searchRequest(ctx, "/documents/search", body), WithoutDocumentSearch(audit))
	}
	for i, body := range []string{`{` + searchedYear + `}`, `{` + searchedYear + `,"limit":0}`, `{}`} {
		rec := ask(time.Now().Add(time.Hour), body)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		requirePrivate(t, rec)
		requireErrorBody(t, rec.Body.String(), "validation", "filter_metadata is unavailable with AUTHZ_MODE=grants")
		require.Len(t, audit.events, i+1)
		require.Equal(t, domain.SecurityAuditEvent{TenantID: principal.TenantID, PrincipalID: principal.ID, Action: "document_list", Outcome: "deny", Reason: "metadata_unsupported"}, audit.events[i])
	}
	require.Equal(t, http.StatusUnauthorized, ask(time.Now().Add(-time.Hour), `{}`).Code)
	require.Equal(t, "credential_expired", audit.events[3].Reason)
	require.Empty(t, store.searches)
}
