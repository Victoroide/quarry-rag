package client_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocuments(t *testing.T) {
	next := "00000000-0000-4000-8000-000000000003"
	summary := client.DocumentSummary{ID: "00000000-0000-4000-8000-000000000001", DocType: "guide", Status: "completed", ChunkCount: 2, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	summary.IndexVisibility = "sample_seen"
	summary.IndexVisibilityObservedAt = &summary.CreatedAt
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "synthetic-token", r.Header.Get("X-Service-Token"))
		switch r.Method + " " + r.URL.Path {
		case "GET /api/documents":
			assert.Equal(t, "after=00000000-0000-4000-8000-000000000002&include_index_visibility=true&limit=2", r.URL.RawQuery)
			writeJSON(t, w, client.DocumentPage{Documents: []client.DocumentSummary{summary}, Count: 1, NextAfter: &next})
		case "GET /api/documents/00000000-0000-4000-8000-000000000001":
			assert.Equal(t, "include_index_visibility=true", r.URL.RawQuery)
			writeJSON(t, w, summary)
		case "DELETE /api/documents/00000000-0000-4000-8000-000000000001":
			writeJSON(t, w, client.DeleteResponse{Deleted: true, DocID: "00000000-0000-4000-8000-000000000001"})
		case "GET /api/documents/00000000-0000-4000-8000-000000000001/file":
			writeJSON(t, w, client.FileURL{URL: "/synthetic-download", ExpiresIn: 900})
		default:
			t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	page, err := c.ListDocuments(t.Context(), client.ListOptions{Limit: 2, After: "00000000-0000-4000-8000-000000000002", IncludeIndexVisibility: true})
	require.NoError(t, err)
	assert.Equal(t, []client.DocumentSummary{summary}, page.Documents)
	assert.Equal(t, &next, page.NextAfter)
	got, err := c.GetDocumentWithIndexVisibility(t.Context(), "00000000-0000-4000-8000-000000000001")
	require.NoError(t, err)
	assert.Equal(t, &summary, got)
	deleted, err := c.DeleteDocument(t.Context(), "00000000-0000-4000-8000-000000000001")
	require.NoError(t, err)
	assert.Equal(t, &client.DeleteResponse{Deleted: true, DocID: "00000000-0000-4000-8000-000000000001"}, deleted)
	file, err := c.DocumentFileURL(t.Context(), "00000000-0000-4000-8000-000000000001")
	require.NoError(t, err)
	assert.Equal(t, &client.FileURL{URL: "/synthetic-download", ExpiresIn: 900}, file)
}

func TestListDocumentsDefaultsToPage(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "limit=100", r.URL.RawQuery)
		writeJSON(t, w, client.DocumentPage{Documents: []client.DocumentSummary{}})
	})
	_, err := c.ListDocuments(t.Context(), client.ListOptions{})
	require.NoError(t, err)
}

func TestDocumentIDIsOnePathSegment(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/documents/id%2Fwith%3Freserved%23characters", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery)
		writeJSON(t, w, client.DocumentSummary{})
	})
	_, err := c.GetDocument(t.Context(), "id/with?reserved#characters")
	require.NoError(t, err)
}

func TestListDocumentsCollectionEncoding(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "café & reports", r.URL.Query().Get("collection"))
		require.Equal(t, "100", r.URL.Query().Get("limit"))
		writeJSON(t, w, client.DocumentPage{Documents: []client.DocumentSummary{}})
	})
	_, err := c.ListDocuments(t.Context(), client.ListOptions{Collection: "café & reports"})
	require.NoError(t, err)
}

func TestDocumentIncarnationReads(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const incarnation = "2d43ca14-76bc-4f72-bf85-e7a607a1197d"
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "synthetic-token", r.Header.Get("X-Service-Token"))
		summary := map[string]string{"document_id": id, "incarnation": incarnation}
		switch r.URL.Path {
		case "/api/documents":
			assert.Equal(t, "after=cursor&collection=archive&include_incarnation=true&limit=100", r.URL.RawQuery)
			writeJSON(t, w, map[string]any{"documents": []any{summary}, "count": 1, "next_after": id})
		case "/api/documents/" + id:
			assert.Equal(t, "include_incarnation=true", r.URL.RawQuery)
			writeJSON(t, w, summary)
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	summary, err := c.GetDocumentWithIncarnation(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, id, summary.ID)
	require.Equal(t, incarnation, summary.Incarnation)
	page, err := c.ListDocumentsWithIncarnation(t.Context(), client.ListOptions{Collection: "archive", After: "cursor"})
	require.NoError(t, err)
	require.Equal(t, 1, page.Count)
	require.Equal(t, &summary.ID, page.NextAfter)
	require.Equal(t, []client.DocumentIncarnationSummary{*summary}, page.Documents)
}

func TestGetDocumentWithOptionsSendsOnlyTheRequestedFields(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const incarnation = "2d43ca14-76bc-4f72-bf85-e7a607a1197d"
	observedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	metadata := map[string]any{
		"doc_type":    "guide",
		"source_file": "handbook.md",
		"owner":       map[string]any{"name": "Ada", "tier": float64(2)},
		"tags":        []any{"ops", "v2"},
	}
	for mask := range 16 {
		opts := client.DocumentOptions{
			IncludeIncarnation:     mask&1 != 0,
			IncludeIndexVisibility: mask&2 != 0,
			IncludePDFCoverage:     mask&4 != 0,
			IncludeMetadata:        mask&8 != 0,
		}
		var parts []string
		if opts.IncludeIncarnation {
			parts = append(parts, "include_incarnation=true")
		}
		if opts.IncludeIndexVisibility {
			parts = append(parts, "include_index_visibility=true")
		}
		if opts.IncludeMetadata {
			parts = append(parts, "include_metadata=true")
		}
		if opts.IncludePDFCoverage {
			parts = append(parts, "include_pdf_coverage=true")
		}
		query := strings.Join(parts, "&")
		name := query
		if name == "" {
			name = "none"
		}
		t.Run(name, func(t *testing.T) {
			var requests int
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/documents/"+id, r.URL.Path)
				assert.Equal(t, query, r.URL.RawQuery)
				summary := map[string]any{"document_id": id, "status": "completed"}
				if opts.IncludeIncarnation {
					summary["incarnation"] = incarnation
				}
				if opts.IncludeIndexVisibility {
					summary["index_visibility"] = "writes_indexed"
					summary["index_visibility_observed_at"] = observedAt
				}
				if opts.IncludePDFCoverage {
					summary["pdf_coverage"] = "pending"
				}
				if opts.IncludeMetadata {
					summary["metadata"] = metadata
				}
				writeJSON(t, w, summary)
			})
			got, err := c.GetDocumentWithOptions(t.Context(), id, opts)
			require.NoError(t, err)
			require.Equal(t, 1, requests)
			assert.Equal(t, id, got.ID)
			assert.Equal(t, opts.IncludeIncarnation, got.Incarnation == incarnation)
			assert.Equal(t, opts.IncludeIndexVisibility, got.IndexVisibility == "writes_indexed")
			assert.Equal(t, opts.IncludePDFCoverage, got.PDFCoverage == "pending")
			if opts.IncludeMetadata {
				assert.Equal(t, metadata, got.Metadata)
			} else {
				assert.Nil(t, got.Metadata)
			}
		})
	}
}

func TestGetDocumentWithOptionsAgainstAServerThatIgnoresTheField(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "include_incarnation=true&include_metadata=true", r.URL.RawQuery)
		writeJSON(t, w, map[string]any{"document_id": id, "status": "completed"})
	})
	got, err := c.GetDocumentWithOptions(t.Context(), id, client.DocumentOptions{IncludeIncarnation: true, IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, id, got.ID)
	assert.Empty(t, got.Incarnation)
	assert.Nil(t, got.Metadata)
}

func TestGetDocumentReadsTheIngestionAttempts(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.RawQuery, "the attempts need no option")
		writeJSON(t, w, map[string]any{"document_id": id, "status": "processing", "ingestion": map[string]any{
			"attempt": 2, "max_attempts": 5, "next_attempt_at": "2026-01-02T03:09:05Z",
		}})
	})
	got, err := c.GetDocument(t.Context(), id)
	require.NoError(t, err)
	next := time.Date(2026, 1, 2, 3, 9, 5, 0, time.UTC)
	assert.Equal(t, &client.DocumentIngestion{Attempt: 2, MaxAttempts: 5, NextAttemptAt: &next}, got.Ingestion)

	older := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"document_id": id, "status": "processing"})
	})
	got, err = older.GetDocument(t.Context(), id)
	require.NoError(t, err)
	assert.Nil(t, got.Ingestion, "an older server omits the object")
}

func TestListDocumentsWithMetadata(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const secondID = "00000000-0000-4000-8000-000000000002"
	nested := map[string]any{
		"doc_type": "guide",
		"owner":    map[string]any{"name": "José", "count": float64(7)},
		"labels":   []any{"alpha", true},
	}
	t.Run("zero limit defaults to 100 and round trips nested and empty metadata", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/documents", r.URL.Path)
			assert.Equal(t, "include_metadata=true&limit=100", r.URL.RawQuery)
			writeJSON(t, w, map[string]any{
				"documents": []map[string]any{
					{"document_id": id, "status": "completed", "metadata": nested},
					{"document_id": secondID, "status": "completed", "metadata": map[string]any{}},
				},
				"count":      2,
				"next_after": secondID,
			})
		})
		page, err := c.ListDocuments(t.Context(), client.ListOptions{IncludeMetadata: true})
		require.NoError(t, err)
		require.Len(t, page.Documents, 2)
		assert.Equal(t, nested, page.Documents[0].Metadata)
		require.NotNil(t, page.Documents[1].Metadata)
		assert.Empty(t, page.Documents[1].Metadata)
		require.NotNil(t, page.NextAfter)
		assert.Equal(t, secondID, *page.NextAfter)

		emptyEncoded, err := json.Marshal(page.Documents[1])
		require.NoError(t, err)
		assert.Contains(t, string(emptyEncoded), `"metadata":{}`)
	})

	t.Run("list with incarnation combines metadata query", func(t *testing.T) {
		const incarnation = "2d43ca14-76bc-4f72-bf85-e7a607a1197d"
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "include_incarnation=true&include_metadata=true&limit=25", r.URL.RawQuery)
			writeJSON(t, w, map[string]any{
				"documents":  []map[string]any{{"document_id": id, "incarnation": incarnation, "metadata": nested}},
				"count":      1,
				"next_after": id,
			})
		})
		page, err := c.ListDocumentsWithIncarnation(t.Context(), client.ListOptions{Limit: 25, IncludeMetadata: true})
		require.NoError(t, err)
		require.Len(t, page.Documents, 1)
		assert.Equal(t, incarnation, page.Documents[0].Incarnation)
		assert.Equal(t, nested, page.Documents[0].Metadata)
	})

	t.Run("older server omits metadata", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "include_metadata=true&limit=10", r.URL.RawQuery)
			writeJSON(t, w, map[string]any{
				"documents":  []map[string]any{{"document_id": id, "status": "completed"}},
				"count":      1,
				"next_after": nil,
			})
		})
		page, err := c.ListDocuments(t.Context(), client.ListOptions{Limit: 10, IncludeMetadata: true})
		require.NoError(t, err)
		require.Len(t, page.Documents, 1)
		assert.Nil(t, page.Documents[0].Metadata)

		encoded, err := json.Marshal(page.Documents[0])
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), `"metadata"`)
	})
}

func TestListDocumentsSendsTheExactQueryForEveryMetadataCombination(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	for mask := range 8 {
		for _, withIncarnation := range []bool{false, true} {
			opts := client.ListOptions{
				Limit:                  7,
				After:                  id,
				Collection:             "tenant-a",
				IncludeIndexVisibility: mask&1 != 0,
				IncludePDFCoverage:     mask&2 != 0,
				IncludeMetadata:        mask&4 != 0,
			}
			parts := []string{"after=" + id, "collection=tenant-a", "limit=7"}
			if withIncarnation {
				parts = append(parts, "include_incarnation=true")
			}
			if opts.IncludeIndexVisibility {
				parts = append(parts, "include_index_visibility=true")
			}
			if opts.IncludePDFCoverage {
				parts = append(parts, "include_pdf_coverage=true")
			}
			if opts.IncludeMetadata {
				parts = append(parts, "include_metadata=true")
			}
			slices.Sort(parts)
			query := strings.Join(parts, "&")
			t.Run(query, func(t *testing.T) {
				var requests int
				c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
					requests++
					assert.Equal(t, query, r.URL.RawQuery)
					writeJSON(t, w, map[string]any{"documents": []any{}, "count": 0, "next_after": nil})
				})
				var err error
				if withIncarnation {
					_, err = c.ListDocumentsWithIncarnation(t.Context(), opts)
				} else {
					_, err = c.ListDocuments(t.Context(), opts)
				}
				require.NoError(t, err)
				assert.Equal(t, 1, requests)
			})
		}
	}
}

func TestDocumentMetadataIntegerBeyondTwoToTheFiftyThreeLosesPrecision(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"document_id":"` + id + `","status":"completed","metadata":{"exact":9007199254740992,"rounded":9007199254740993}}`))
		assert.NoError(t, err)
	})
	got, err := c.GetDocumentWithOptions(t.Context(), id, client.DocumentOptions{IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, float64(9007199254740992), got.Metadata["exact"])
	assert.Equal(t, float64(9007199254740992), got.Metadata["rounded"])
}
