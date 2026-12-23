package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestScopedStatusShowsTheSameAttemptsToWhoSeesTheStatus(t *testing.T) {
	tenant := uuid.NewString()
	owner := domain.Principal{ID: uuid.NewString(), TenantID: tenant}
	outsider := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	const processing, completed = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	cause := "dial tcp 10.1.2.3:5432: connection refused"
	next := time.Date(2026, 1, 2, 3, 9, 5, 0, time.UTC)
	store := newScopedMockStore(owner, outsider)
	store.docs[processing] = &scopedMemoryEntry{owner: owner, summary: domain.DocumentSummary{
		ID: processing, Status: "processing", LastError: &cause, Ingestion: &domain.DocumentIngestion{Attempt: 3, NextAttemptAt: &next},
	}}
	store.docs[completed] = &scopedMemoryEntry{owner: owner, summary: domain.DocumentSummary{
		ID: completed, Status: "completed", Ingestion: &domain.DocumentIngestion{Attempt: 1},
	}}
	get := func(h http.HandlerFunc, id string, principal *domain.Principal) *httptest.ResponseRecorder {
		return serveScoped(h, http.MethodGet, "/documents/"+id, principal, time.Now().Add(time.Minute))
	}

	status := DocumentStatusHandler(store, WithScopedStatus(), WithStatusMaxAttempts(5))
	rec := get(status, processing, &owner)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"ingestion":{"attempt":3,"max_attempts":5,"next_attempt_at":"2026-01-02T03:09:05Z"}`)
	require.NotContains(t, rec.Body.String(), cause)
	require.NotContains(t, rec.Body.String(), "last_error")
	require.NotContains(t, get(status, completed, &owner).Body.String(), "ingestion")
	require.Equal(t, http.StatusNotFound, get(status, processing, &outsider).Code, "who does not see the status does not see the attempts")

	rec = get(DocumentStatusHandler(store, WithScopedStatus()), processing, &owner)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "ingestion", "attempts without the limit would mislead")
}
