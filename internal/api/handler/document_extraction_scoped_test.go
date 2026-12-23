package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// scopedExtractionStore returns the extraction only from the lister that reads it.
type scopedExtractionStore struct {
	*scopedMockStore
	extraction *scopedMockStore
}

func (s scopedExtractionStore) WithScopedExtraction() domain.ScopedDocumentLister {
	return s.extraction
}

func TestScopedOutdatedExtractionStaysWithinTheReadableDocuments(t *testing.T) {
	tenant := uuid.NewString()
	owner := domain.Principal{ID: uuid.NewString(), TenantID: tenant}
	peer := domain.Principal{ID: uuid.NewString(), TenantID: tenant}
	plain, extraction := newScopedMockStore(owner, peer), newScopedMockStore(owner, peer)
	add := func(id string, principal domain.Principal, outdated bool) {
		summary := domain.DocumentSummary{ID: id, Status: "completed"}
		plain.docs[id] = &scopedMemoryEntry{owner: principal, summary: summary}
		summary.Extraction = &domain.DocumentExtraction{Version: new(1), Outdated: outdated}
		extraction.docs[id] = &scopedMemoryEntry{owner: principal, summary: summary}
	}
	const first, foreign, last = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003"
	add(first, owner, false)
	add(foreign, peer, true)
	add(last, owner, true)
	store := scopedExtractionStore{plain, extraction}
	list := ListDocumentsHandler(store, WithScopedListing(), withScopedStreamBatchSize(1))
	get := func(h http.HandlerFunc, path string) (body struct {
		Documents []domain.DocumentSummary `json:"documents"`
		Count     int                      `json:"count"`
		NextAfter *string                  `json:"next_after"`
	}) {
		t.Helper()
		rec := serveScoped(h, http.MethodGet, path, &owner, time.Now().Add(time.Minute))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), foreign)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Len(t, body.Documents, body.Count)
		return body
	}
	page := get(list, "/documents?outdated_extraction=true&limit=1")
	require.Zero(t, page.Count)
	require.Equal(t, new(first), page.NextAfter, "the cursor is a document the caller may read")
	page = get(list, "/documents?outdated_extraction=true&include_extraction=true&limit=1&after="+first)
	require.Equal(t, 1, page.Count)
	require.Equal(t, last, page.Documents[0].ID)
	require.Equal(t, &domain.DocumentExtraction{Version: new(1), Outdated: true}, page.Documents[0].Extraction)
	stream := get(list, "/documents?outdated_extraction=true")
	require.Equal(t, 1, stream.Count)
	require.Nil(t, stream.Documents[0].Extraction)
	require.Equal(t, 2, get(list, "/documents?limit=10").Count)

	rec := serveScoped(list, http.MethodGet, "/documents?outdated_extraction=yes", &owner, time.Now().Add(time.Minute))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	without := ListDocumentsHandler(plain, WithScopedListing())
	rec = serveScoped(without, http.MethodGet, "/documents?outdated_extraction=true", &owner, time.Now().Add(time.Minute))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /documents/{doc_id}", DocumentStatusHandler(store, WithScopedStatus()))
	rec = serveScoped(mux.ServeHTTP, http.MethodGet, "/documents/"+last+"?include_extraction=true", &owner, time.Now().Add(time.Minute))
	require.Contains(t, rec.Body.String(), `"extraction":{"version":1,"outdated":true}`)
}

// changingScopedStore raises the policy revision before its third page.
type changingScopedStore struct {
	*scopedMockStore
	pages int
}

func (s *changingScopedStore) WithScopedExtraction() domain.ScopedDocumentLister { return s }

func (s *changingScopedStore) ListScopedDocumentsPage(ctx context.Context, principal domain.Principal, after string, limit int, collection string, includeIncarnation bool) (domain.ScopedDocumentPage, error) {
	s.pages++
	if s.pages == 3 {
		s.mu.Lock()
		s.revision++
		s.mu.Unlock()
	}
	return s.scopedMockStore.ListScopedDocumentsPage(ctx, principal, after, limit, collection, includeIncarnation)
}

// TestScopedOutdatedStreamIsAuditedAsThePlainOne lists 5 documents of which only the
// last is outdated, in batches of one.
func TestScopedOutdatedStreamIsAuditedAsThePlainOne(t *testing.T) {
	owner := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	list := func(path string, changes bool) (reasons []string, body string) {
		plain := newScopedMockStore(owner)
		for n := range 5 {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", n+1)
			plain.docs[id] = &scopedMemoryEntry{owner: owner, summary: domain.DocumentSummary{ID: id, Status: "completed", Extraction: &domain.DocumentExtraction{Outdated: n == 4}}}
		}
		store := &changingScopedStore{scopedMockStore: plain}
		if !changes {
			store.pages = 3
		}
		audit := &auditMock{}
		rec := serveScoped(ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit), withScopedStreamBatchSize(1)), http.MethodGet, path, &owner, time.Now().Add(time.Minute))
		require.Equal(t, http.StatusOK, rec.Code)
		for _, event := range audit.events {
			reasons = append(reasons, event.Reason)
		}
		return reasons, rec.Body.String()
	}
	for _, path := range []string{"/documents", "/documents?outdated_extraction=true"} {
		reasons, body := list(path, false)
		require.Equal(t, []string{"authorized"}, reasons, path)
		require.True(t, json.Valid([]byte(body)), body)
		reasons, body = list(path, true)
		require.Equal(t, []string{"authorized", "policy_changed"}, reasons, path)
		require.False(t, json.Valid([]byte(body)), "a stopped listing stays incomplete")
	}
}
