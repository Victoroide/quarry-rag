package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const summaryIncarnation = "00000000-0000-4000-8000-000000000009"

type incarnationStore struct{ summaryStore }

func (s incarnationStore) WithDocumentIncarnations() domain.DocumentLister { return s }

// metadataStore counts how often the metadata projection is selected.
type metadataStore struct {
	incarnationStore
	selected *int
}

func (s metadataStore) WithDocumentIncarnations() domain.DocumentLister { return s }

func (s metadataStore) WithDocumentMetadata() domain.DocumentLister {
	*s.selected++
	return s
}

func newMetadataStore() metadataStore {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return metadataStore{selected: new(int), incarnationStore: incarnationStore{summaryStore{documents: []domain.DocumentSummary{
		{ID: summaryFirstID, DocType: "manual", Status: "completed", CreatedAt: now, UpdatedAt: now, Incarnation: summaryIncarnation, PDFCoverage: domain.PDFPartial, Metadata: json.RawMessage(`{"owner": {"name": "José"}, "n": 12345678901234567890}`)},
		{ID: summarySecondID, DocType: "manual", Status: "processing", CreatedAt: now, UpdatedAt: now, Incarnation: summaryIncarnation},
	}}}}
}

func TestResponsesWithoutMetadataAreUnchanged(t *testing.T) {
	const first = `{"document_id":"` + summaryFirstID + `","doc_type":"manual","collection":"","status":"completed","chunk_count":0,"file_name":null,"file_type":null,"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z","completed_at":null}`
	const second = `{"document_id":"` + summarySecondID + `","doc_type":"manual","collection":"","status":"processing","chunk_count":0,"file_name":null,"file_type":null,"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z","completed_at":null}`
	const incarnation = `,"incarnation":"` + summaryIncarnation + `"}`
	store := newMetadataStore()
	router := api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: store})
	for _, tc := range []struct{ path, want string }{
		{"/documents/" + summaryFirstID, first + "\n"},
		{"/documents/" + summaryFirstID + "?include_incarnation=true", first[:len(first)-1] + incarnation + "\n"},
		{"/documents/" + summaryFirstID + "?include_metadata=%", first + "\n"},
		{"/documents", `{"documents":[` + first + `,` + second + `],"count":2}` + "\n"},
		{"/documents?limit=1000", `{"documents":[` + first + `,` + second + `],"count":2,"next_after":null}` + "\n"},
	} {
		rec := summaryRequest(t, router, tc.path, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, tc.want, rec.Body.String(), tc.path)
	}
	// Like the other selectors, only one literal true enables the projection.
	for _, option := range []string{"include_metadata=false", "include_metadata=True", "include_metadata=1", "include_metadata=", "include_metadata", "include_metadata=true&include_metadata=true", "include_metadata=true&include_metadata=false"} {
		for path, want := range map[string]string{
			"/documents/" + summaryFirstID + "?": first + "\n",
			"/documents?":                        `{"documents":[` + first + `,` + second + `],"count":2}` + "\n",
			"/documents?limit=500&":              `{"documents":[` + first + `,` + second + `],"count":2,"next_after":null}` + "\n",
		} {
			rec := summaryRequest(t, router, path+option, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, want, rec.Body.String(), path+option)
		}
	}
	require.Zero(t, *store.selected, "the metadata projection must not be selected without the parameter")
}

func TestMetadataCombinesWithOtherSelectors(t *testing.T) {
	store := newMetadataStore()
	router := api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: store})
	for mask := range 8 {
		query := "include_metadata=true"
		incarnation, visibility, coverage := mask&1 != 0, mask&2 != 0, mask&4 != 0
		if incarnation {
			query += "&include_incarnation=true"
		}
		if visibility {
			query += "&include_index_visibility=true"
		}
		if coverage {
			query += "&include_pdf_coverage=true"
		}
		t.Run(query, func(t *testing.T) {
			check := func(body map[string]json.RawMessage) {
				t.Helper()
				require.Equal(t, `{"owner":{"name":"José"},"n":12345678901234567890}`, string(body["metadata"]))
				for name, want := range map[string]bool{"incarnation": incarnation, "index_visibility": visibility, "pdf_coverage": coverage} {
					_, present := body[name]
					require.Equal(t, want, present, name)
				}
			}
			rec := summaryRequest(t, router, "/documents/"+summaryFirstID+"?"+query, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var status map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
			check(status)

			rec = summaryRequest(t, router, "/documents?limit=2&"+query, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var page struct {
				Documents []map[string]json.RawMessage `json:"documents"`
				Count     int                          `json:"count"`
				NextAfter string                       `json:"next_after"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
			require.Equal(t, 2, page.Count)
			require.Equal(t, summarySecondID, page.NextAfter)
			check(page.Documents[0])
			require.Equal(t, `{}`, string(page.Documents[1]["metadata"]), "a document without metadata has an empty object")
		})
	}
}

func TestMetadataListingRequiresSmallPage(t *testing.T) {
	const message = `{"error":"validation","message":"include_metadata requires limit between 1 and 100"}`
	store := newMetadataStore()
	for _, target := range []domain.ChunkStore{store, summaryStore{}, summaryLegacyStore{}} {
		h := handler.ListDocumentsHandler(target)
		for _, query := range []string{"", "&limit=", "&limit=0", "&limit=-1", "&limit=101", "&limit=1000", "&limit=abc", "&limit=1&limit=1", "&after=" + summaryFirstID} {
			rec := summaryRequest(t, h, "/documents?include_metadata=true"+query, "")
			require.Equal(t, http.StatusBadRequest, rec.Code, query)
			require.JSONEq(t, message, rec.Body.String(), query)
		}
	}
	require.Zero(t, *store.selected)
	for _, limit := range []int{1, 100} {
		rec := summaryRequest(t, handler.ListDocumentsHandler(store), fmt.Sprintf("/documents?include_metadata=true&limit=%d", limit), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	rec := summaryRequest(t, handler.ListDocumentsHandler(store), "/documents?include_metadata=true&limit=100&after=bad", "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "after must be a valid UUID")
}

func TestMetadataListingContinuesUntilEmptyPage(t *testing.T) {
	h := handler.ListDocumentsHandler(newMetadataStore())
	for _, tc := range []struct {
		query string
		count int
		next  *string
	}{
		{"limit=100&include_metadata=true", 2, new(summarySecondID)},
		{"limit=100&include_metadata=true&after=" + summaryFirstID, 1, new(summarySecondID)},
		{"limit=100&include_metadata=true&after=" + summarySecondID, 0, nil},
		{"limit=100", 2, nil},
		{"limit=100&after=" + summaryFirstID, 1, nil},
	} {
		rec := summaryRequest(t, h, "/documents?"+tc.query, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var page struct {
			Count     int     `json:"count"`
			NextAfter *string `json:"next_after"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
		require.Equal(t, tc.count, page.Count, tc.query)
		require.Equal(t, tc.next, page.NextAfter, tc.query)
		require.Contains(t, rec.Body.String(), `"next_after":`, tc.query)
	}
}

func TestMetadataRequiresStoreSupport(t *testing.T) {
	for name, store := range map[string]domain.ChunkStore{"legacy": summaryLegacyStore{}, "summaries": summaryStore{}, "incarnations": incarnationStore{}} {
		t.Run(name, func(t *testing.T) {
			router := api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: store})
			for _, path := range []string{"/documents?limit=1&", "/documents/" + summaryFirstID + "?"} {
				for _, query := range []string{"include_metadata=true", "include_metadata=true&include_incarnation=true"} {
					rec := summaryRequest(t, router, path+query, "")
					require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), `"error":"unavailable"`)
				}
			}
		})
	}
}

type failingWriter struct{ header http.Header }

func (w failingWriter) Header() http.Header     { return w.header }
func (failingWriter) WriteHeader(int)           {}
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("connection closed") }

func TestMetadataStaysOutOfLogsErrorsAndTraces(t *testing.T) {
	const secret = "private-metadata-value"
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		require.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context())))
		otel.SetTracerProvider(previous)
	})
	for _, failure := range []error{nil, errors.New("database unavailable")} {
		store := newMetadataStore()
		store.documents[0].Metadata = json.RawMessage(`{"note":"` + secret + `"}`)
		store.err = failure
		router := api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: store})
		for _, path := range []string{"/documents?include_metadata=true&limit=1", "/documents/" + summaryFirstID + "?include_metadata=true"} {
			rec := summaryRequest(t, router, path, "")
			if failure == nil {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Body.String(), secret)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
				require.NoError(t, err)
				router.ServeHTTP(failingWriter{http.Header{}}, req)
				continue
			}
			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.NotContains(t, rec.Body.String(), secret)
		}
	}
	require.Contains(t, logs.String(), "connection closed")
	require.Contains(t, logs.String(), "database unavailable")
	require.NotContains(t, logs.String(), secret)
	require.NotEmpty(t, recorder.Ended())
	for _, span := range recorder.Ended() {
		require.NotContains(t, fmt.Sprint(span.Name(), span.Attributes(), span.Events(), span.Status()), secret)
	}
}
