package client_test

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	changedID          = "10000000-0000-4000-8000-000000000004"
	changedIncarnation = "2d43ca14-76bc-4f72-bf85-e7a607a1197d"
)

// sentChange is what the service received.
type sentChange struct {
	method, path, contentType, token string
	incarnation                      []string
	body                             string
}

type changeRecorder struct {
	mu   sync.Mutex
	sent []sentChange
}

func (r *changeRecorder) all() []sentChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sentChange(nil), r.sent...)
}

// changeServer answers every request with the given status and body, and records what it received.
func changeServer(t *testing.T, status int, answer string, opts ...client.Option) (*client.Client, *changeRecorder) {
	t.Helper()
	recorder := new(changeRecorder)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		recorder.mu.Lock()
		recorder.sent = append(recorder.sent, sentChange{
			method: r.Method, path: r.URL.EscapedPath(), contentType: r.Header.Get("Content-Type"),
			token: r.Header.Get("X-Service-Token"), incarnation: r.Header.Values("X-Document-Incarnation"), body: string(body),
		})
		recorder.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, err = io.WriteString(w, answer)
		assert.NoError(t, err)
	}))
	t.Cleanup(s.Close)
	c, err := client.New(s.URL+"/api", append([]client.Option{client.WithServiceToken("synthetic-token")}, opts...)...)
	require.NoError(t, err)
	return c, recorder
}

const changedAnswer = `{"document_id":"` + changedID + `","incarnation":"` + changedIncarnation + `","metadata":{"doc_type":"contract","department":"legal"}}`

func TestUpdateDocumentSendsOnlyWhatTheCallerNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		change client.DocumentChangeRequest
		body   string
	}{
		"both": {
			client.DocumentChangeRequest{SetMetadata: map[string]any{"department": "legal", "year": 2024}, RemoveMetadata: []string{"draft"}},
			`{"set_metadata":{"department":"legal","year":2024},"remove_metadata":["draft"]}`,
		},
		"only fields to set":    {client.DocumentChangeRequest{SetMetadata: map[string]any{"a": true}}, `{"set_metadata":{"a":true}}`},
		"only names to remove":  {client.DocumentChangeRequest{RemoveMetadata: []string{"a", "b"}}, `{"remove_metadata":["a","b"]}`},
		"empty object and name": {client.DocumentChangeRequest{SetMetadata: map[string]any{}, RemoveMetadata: []string{"a"}}, `{"set_metadata":{},"remove_metadata":["a"]}`},
		"empty list is left out": {
			client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}, RemoveMetadata: []string{}},
			`{"set_metadata":{"a":1}}`,
		},
		"nothing":            {client.DocumentChangeRequest{}, `{}`},
		"null is a value":    {client.DocumentChangeRequest{SetMetadata: map[string]any{"a": nil}}, `{"set_metadata":{"a":null}}`},
		"object and list":    {client.DocumentChangeRequest{SetMetadata: map[string]any{"a": map[string]any{"b": []any{1, "x"}}}}, `{"set_metadata":{"a":{"b":[1,"x"]}}}`},
		"name with a dot":    {client.DocumentChangeRequest{RemoveMetadata: []string{"a.b", ""}}, `{"remove_metadata":["a.b",""]}`},
		"upper case is kept": {client.DocumentChangeRequest{SetMetadata: map[string]any{"Legal": "Yes"}}, `{"set_metadata":{"Legal":"Yes"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			c, recorder := changeServer(t, http.StatusOK, changedAnswer)
			_, err := c.UpdateDocument(t.Context(), changedID, tc.change)
			require.NoError(t, err)
			require.Equal(t, []sentChange{{method: http.MethodPatch, path: "/api/documents/" + changedID, contentType: "application/json", token: "synthetic-token", body: tc.body}}, recorder.all())
		})
	}
}

func TestUpdateDocumentKeepsEveryDigitOfANumber(t *testing.T) {
	c, recorder := changeServer(t, http.StatusOK, changedAnswer)
	_, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{
		"above":  json.Number("9007199254740993"),
		"wide":   json.Number("1234567890123456789012345678.10"),
		"max":    uint64(math.MaxUint64),
		"signed": int64(math.MinInt64),
		"list":   []any{json.Number("12345678901234567890.50")},
	}})
	require.NoError(t, err)
	require.JSONEq(t, `{"set_metadata":{"above":9007199254740993,"wide":1234567890123456789012345678.10,"max":18446744073709551615,"signed":-9223372036854775808,"list":[12345678901234567890.50]}}`, recorder.all()[0].body)
	for _, digits := range []string{"9007199254740993", "1234567890123456789012345678.10", "18446744073709551615", "12345678901234567890.50"} {
		require.Contains(t, recorder.all()[0].body, digits, "the digits are sent as the caller wrote them")
	}
}

func TestUpdateDocumentSendsTheIncarnationInTheHeader(t *testing.T) {
	c, recorder := changeServer(t, http.StatusOK, changedAnswer)
	change := client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}}

	_, err := c.UpdateDocument(t.Context(), changedID, change)
	require.NoError(t, err)
	change.Incarnation = strings.ToUpper(changedIncarnation)
	_, err = c.UpdateDocument(t.Context(), changedID, change)
	require.NoError(t, err)

	sent := recorder.all()
	require.Len(t, sent, 2)
	require.Nil(t, sent[0].incarnation, "without an incarnation a request has no precondition")
	require.Equal(t, []string{changedIncarnation}, sent[1].incarnation, "one canonical, lower case value")
	require.Equal(t, sent[0].body, sent[1].body, "the incarnation is not part of the body")
}

func TestUpdateDocumentRefusesBeforeSendingARequest(t *testing.T) {
	c, recorder := changeServer(t, http.StatusOK, changedAnswer)
	set := map[string]any{"a": 1}

	_, err := c.UpdateDocument(t.Context(), "", client.DocumentChangeRequest{SetMetadata: set})
	require.ErrorIs(t, err, client.ErrDocumentIDRequired)

	for name, incarnation := range map[string]string{
		"too short":    changedIncarnation[:35],
		"unhyphenated": strings.ReplaceAll(changedIncarnation, "-", ""),
		"padded":       " " + changedIncarnation,
		"not hex":      strings.Replace(changedIncarnation, "2", "g", 1),
		"two values":   changedIncarnation + "," + changedIncarnation,
		"braces":       "{" + changedIncarnation[1:35] + "}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: set, Incarnation: incarnation})
			require.ErrorIs(t, err, client.ErrInvalidIncarnation)
		})
	}

	for name, value := range map[string]any{
		"NaN":                  math.NaN(),
		"infinity":             math.Inf(1),
		"invalid number":       json.Number("12e"),
		"channel":              make(chan int),
		"nested in a list":     []any{map[string]any{"a": math.Inf(-1)}},
		"function as a field":  func() {},
		"unsupported map keys": map[bool]string{true: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": value}})
			require.ErrorContains(t, err, "encode request")
		})
	}
	require.Empty(t, recorder.all(), "nothing reached the service")
}

func TestUpdateDocumentEscapesTheID(t *testing.T) {
	c, recorder := changeServer(t, http.StatusOK, changedAnswer)
	_, err := c.UpdateDocument(t.Context(), "a/b?c#d", client.DocumentChangeRequest{RemoveMetadata: []string{"a"}})
	require.NoError(t, err)
	require.Equal(t, "/api/documents/a%2Fb%3Fc%23d", recorder.all()[0].path)
}

func TestUpdateDocumentReturnsTheStoredMetadata(t *testing.T) {
	const answer = `{"document_id":"` + changedID + `","incarnation":"` + changedIncarnation + `","metadata":{"doc_type":"contract","year":2024,"id":9007199254740993,"price":10.50,"draft":null,"owner":{"level":3},"tags":["a",1]}}`
	t.Run("default", func(t *testing.T) {
		c, _ := changeServer(t, http.StatusOK, answer)
		got, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{"year": 2024}})
		require.NoError(t, err)
		require.Equal(t, &client.DocumentChangeResponse{DocumentID: changedID, Incarnation: changedIncarnation, Metadata: map[string]any{
			"doc_type": "contract", "year": float64(2024), "id": float64(9007199254740992), "price": 10.5, "draft": nil,
			"owner": map[string]any{"level": float64(3)}, "tags": []any{"a", float64(1)},
		}}, got)
	})
	t.Run("exact numbers", func(t *testing.T) {
		c, _ := changeServer(t, http.StatusOK, answer, client.WithExactMetadataNumbers())
		got, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{"year": 2024}})
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			"doc_type": "contract", "year": json.Number("2024"), "id": json.Number("9007199254740993"), "price": json.Number("10.50"), "draft": nil,
			"owner": map[string]any{"level": json.Number("3")}, "tags": []any{"a", json.Number("1")},
		}, got.Metadata)
	})
}

func TestUpdateDocumentReportsEveryRefusalAsItCameAndNeverRepeats(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		answer      string
		retryAfter  string
		code, text  string
		retryAfterS int
	}{
		"older service":      {http.StatusMethodNotAllowed, "Method Not Allowed\n", "", "http_error", "Method Not Allowed", 0},
		"validation":         {http.StatusBadRequest, `{"error":"validation","message":"set_metadata must not name doc_type or source_file, which the service sets"}`, "", "validation", "set_metadata must not name doc_type or source_file, which the service sets", 0},
		"grants mode":        {http.StatusBadRequest, `{"error":"validation","message":"metadata changes are unavailable with AUTHZ_MODE=grants"}`, "", "validation", "metadata changes are unavailable with AUTHZ_MODE=grants", 0},
		"no such document":   {http.StatusNotFound, `{"error":"not_found","message":"document not found"}`, "", "not_found", "document not found", 0},
		"open deletion":      {http.StatusConflict, `{"error":"conflict","message":"document has an unfinished deletion"}`, "", "conflict", "document has an unfinished deletion", 0},
		"another lifetime":   {http.StatusPreconditionFailed, `{"error":"precondition","message":"document incarnation does not match the stored document"}`, "", "precondition", "document incarnation does not match the stored document", 0},
		"not JSON":           {http.StatusUnsupportedMediaType, `{"error":"validation","message":"Content-Type must be application/json"}`, "", "validation", "Content-Type must be application/json", 0},
		"document is busy":   {http.StatusServiceUnavailable, `{"error":"busy","message":"document is in use by another operation; retry the same request"}`, "5", "busy", "document is in use by another operation; retry the same request", 5},
		"writers are frozen": {http.StatusServiceUnavailable, `{"error":"frozen","message":"writers are paused"}`, "30", "frozen", "writers are paused", 30},
		"store unavailable":  {http.StatusServiceUnavailable, `{"error":"unavailable","message":"document store unavailable"}`, "", "unavailable", "document store unavailable", 0},
	} {
		t.Run(name, func(t *testing.T) {
			var requests int
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.answer)
			}))
			defer s.Close()
			c, err := client.New(s.URL)
			require.NoError(t, err)
			got, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}})
			require.Nil(t, got)
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tc.status, apiErr.StatusCode)
			require.Equal(t, tc.code, apiErr.Code)
			require.Equal(t, tc.text, apiErr.Message)
			require.EqualValues(t, tc.retryAfterS, apiErr.RetryAfter.Seconds())
			require.Equal(t, 1, requests, "the client does not repeat a request")
		})
	}
}

func TestUpdateDocumentReportsAnAnswerItCannotRead(t *testing.T) {
	for name, answer := range map[string]string{
		"not JSON":      `<html></html>`,
		"trailing data": changedAnswer + `{}`,
		"wrong type":    `{"document_id":"` + changedID + `","metadata":[1]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := changeServer(t, http.StatusOK, answer)
			got, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}})
			require.Nil(t, got)
			var responseErr *client.ResponseError
			require.ErrorAs(t, err, &responseErr)
		})
	}
}

// metadataStore keeps one document and applies a change as the service does.
type metadataStore struct {
	domain.ChunkStore
	mu          sync.Mutex
	incarnation string
	stored      map[string]any
	failure     error
	changes     []domain.DocumentMetadataChange
}

func (s *metadataStore) ChangeDocumentMetadata(_ context.Context, _ domain.DocumentID, change domain.DocumentMetadataChange) (domain.ChangedDocumentMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changes = append(s.changes, change)
	if s.failure != nil {
		return domain.ChangedDocumentMetadata{}, s.failure
	}
	if change.Incarnation != "" && change.Incarnation != s.incarnation {
		return domain.ChangedDocumentMetadata{}, domain.ErrDeletionPreconditionFailed
	}
	for name, value := range change.Set {
		s.stored[name] = value
	}
	for _, name := range change.Remove {
		delete(s.stored, name)
	}
	encoded, err := json.Marshal(s.stored)
	return domain.ChangedDocumentMetadata{Incarnation: s.incarnation, Metadata: encoded, Written: true}, err
}

func changeThroughHandler(t *testing.T, store *metadataStore, opts ...client.Option) *client.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /documents/{doc_id}", handler.ChangeDocumentHandler(store))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	c, err := client.New(server.URL, opts...)
	require.NoError(t, err)
	return c
}

func TestUpdateDocumentThroughTheHandlerOfTheService(t *testing.T) {
	store := &metadataStore{incarnation: changedIncarnation, stored: map[string]any{"doc_type": "contract", "draft": true, "year": json.Number("2023")}}
	c := changeThroughHandler(t, store, client.WithExactMetadataNumbers())

	got, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{
		SetMetadata:    map[string]any{"department": "legal", "year": json.Number("9007199254740993"), "ratio": json.Number("0.12345678901234567891")},
		RemoveMetadata: []string{"draft", "never stored"},
		Incarnation:    strings.ToUpper(changedIncarnation),
	})
	require.NoError(t, err)
	require.Equal(t, changedID, got.DocumentID)
	require.Equal(t, changedIncarnation, got.Incarnation)
	require.Equal(t, map[string]any{
		"doc_type": "contract", "department": "legal", "year": json.Number("9007199254740993"), "ratio": json.Number("0.12345678901234567891"),
	}, got.Metadata)

	require.Len(t, store.changes, 1)
	require.Equal(t, changedIncarnation, store.changes[0].Incarnation)
	require.Equal(t, []string{"draft", "never stored"}, store.changes[0].Remove)
	require.Equal(t, json.Number("9007199254740993"), store.changes[0].Set["year"], "the service received every digit")
}

func TestUpdateDocumentSeesTheRefusalsOfTheService(t *testing.T) {
	for name, tc := range map[string]struct {
		failure error
		change  client.DocumentChangeRequest
		status  int
		code    string
	}{
		"another lifetime": {domain.ErrDeletionPreconditionFailed, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}}, http.StatusPreconditionFailed, "precondition"},
		"no such document": {domain.ErrDocumentNotFound, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}}, http.StatusNotFound, "not_found"},
		"open deletion":    {domain.ErrDocumentDeletionOpen, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}}, http.StatusConflict, "conflict"},
		"document is busy": {domain.ErrDocumentBusy, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}}, http.StatusServiceUnavailable, "busy"},
		"service field":    {nil, client.DocumentChangeRequest{SetMetadata: map[string]any{"doc_type": "memo"}}, http.StatusBadRequest, "validation"},
		"nothing to do":    {nil, client.DocumentChangeRequest{}, http.StatusBadRequest, "validation"},
		"same name twice":  {nil, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}, RemoveMetadata: []string{"a"}}, http.StatusBadRequest, "validation"},
	} {
		t.Run(name, func(t *testing.T) {
			store := &metadataStore{failure: tc.failure, incarnation: changedIncarnation, stored: map[string]any{}}
			c := changeThroughHandler(t, store)
			_, err := c.UpdateDocument(t.Context(), changedID, tc.change)
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tc.status, apiErr.StatusCode)
			require.Equal(t, tc.code, apiErr.Code)
			if tc.failure != nil {
				require.Len(t, store.changes, 1)
			} else {
				require.Empty(t, store.changes, "a refused change never reaches the store")
			}
		})
	}
}

func TestUpdateDocumentWithAnotherIncarnationLeavesTheDocumentAlone(t *testing.T) {
	store := &metadataStore{incarnation: changedIncarnation, stored: map[string]any{"year": 2023}}
	c := changeThroughHandler(t, store)
	_, err := c.UpdateDocument(t.Context(), changedID, client.DocumentChangeRequest{SetMetadata: map[string]any{"year": 2024}, Incarnation: "30000000-0000-4000-8000-000000000006"})
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusPreconditionFailed, apiErr.StatusCode)
	require.Equal(t, map[string]any{"year": 2023}, store.stored)
}
