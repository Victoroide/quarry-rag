package handler_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const internalCause = "dial tcp 10.1.2.3:5432: connection refused"

// ingestionStore holds one document that is being processed and one that is completed. Both carry the
// attempts of a job, as a store would read them in the statement of the status.
func ingestionStore(processing domain.DocumentIngestion) summaryStore {
	cause := internalCause
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return summaryStore{documents: []domain.DocumentSummary{
		{ID: summaryFirstID, Status: "processing", CreatedAt: now, UpdatedAt: now, LastError: &cause, Ingestion: &processing},
		{ID: summarySecondID, Status: "completed", CreatedAt: now, UpdatedAt: now, Ingestion: &domain.DocumentIngestion{Attempt: 1}},
	}}
}

func ingestionRouter(store summaryStore, maxAttempts int) http.Handler {
	return api.NewRouter(&api.RouterDeps{Config: &config.Config{IngestMaxAttempts: maxAttempts}, ChunkStore: store})
}

func TestStatusShowsTheAttemptsOfAProcessingDocument(t *testing.T) {
	next := time.Date(2026, 1, 2, 3, 9, 5, 0, time.UTC)
	router := ingestionRouter(ingestionStore(domain.DocumentIngestion{Attempt: 2, NextAttemptAt: &next}), 5)

	rec := summaryRequest(t, router, "/documents/"+summaryFirstID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"ingestion":{"attempt":2,"max_attempts":5,"next_attempt_at":"2026-01-02T03:09:05Z"}`)
	require.NotContains(t, rec.Body.String(), internalCause, "an attempt never shows the text of its error")
	require.NotContains(t, rec.Body.String(), "last_error")

	rec = summaryRequest(t, router, "/documents/"+summarySecondID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "ingestion", "a completed document has no attempts, whatever the store holds")
}

func TestListingsDoNotShowTheAttempts(t *testing.T) {
	next := time.Date(2026, 1, 2, 3, 9, 5, 0, time.UTC)
	store := ingestionStore(domain.DocumentIngestion{Attempt: 2, NextAttemptAt: &next})
	for _, path := range []string{"/documents", "/documents?limit=10"} {
		rec := summaryRequest(t, ingestionRouter(store, 5), path, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "ingestion", path)
	}
}

func TestStatusKeepsTheAttemptsWithinTheLimit(t *testing.T) {
	router := ingestionRouter(ingestionStore(domain.DocumentIngestion{Attempt: 7}), 5)
	rec := summaryRequest(t, router, "/documents/"+summaryFirstID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Ingestion domain.DocumentIngestion `json:"ingestion"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, domain.DocumentIngestion{Attempt: 5, MaxAttempts: 5}, body.Ingestion, "the claim above the limit fails the document and is no attempt")
	require.NotContains(t, rec.Body.String(), "next_attempt_at")
}

func TestStatusWithoutALimitHasNoAttempts(t *testing.T) {
	router := ingestionRouter(ingestionStore(domain.DocumentIngestion{Attempt: 2}), 0)
	rec := summaryRequest(t, router, "/documents/"+summaryFirstID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "ingestion", "attempts without the limit would mislead")
}
