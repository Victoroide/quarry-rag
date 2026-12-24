package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
)

// DocumentSearchRequest is the POST /documents/search request body.
type DocumentSearchRequest struct {
	FilterMetadata metadataFilter `json:"filter_metadata"`
	Collection     string         `json:"collection,omitempty"`
	FilterDocType  string         `json:"filter_doc_type,omitempty"`
	// Limit is nil for the largest page. Zero asks for the numbers only.
	Limit           *int   `json:"limit,omitempty"`
	After           string `json:"after,omitempty"`
	IncludeMetadata bool   `json:"include_metadata,omitempty"`
}

type documentSearchOptions struct {
	refused bool
	audit   domain.SecurityAuditRecorder
}

// DocumentSearchOption customizes POST /documents/search.
type DocumentSearchOption func(*documentSearchOptions)

// WithoutDocumentSearch refuses and records every request, for grants mode, in
// which answers to well-chosen conditions would reveal metadata.
func WithoutDocumentSearch(recorder domain.SecurityAuditRecorder) DocumentSearchOption {
	return func(opts *documentSearchOptions) { opts.refused, opts.audit = true, recorder }
}

// search returns the validated search of the request.
func (req *DocumentSearchRequest) search() (domain.DocumentSearch, *APIError) {
	refuse := func(message string) (domain.DocumentSearch, *APIError) {
		return domain.DocumentSearch{}, &APIError{Error: "validation", Message: message}
	}
	search := domain.DocumentSearch{Conditions: req.FilterMetadata, Limit: maxMetadataPageLimit, IncludeMetadata: req.IncludeMetadata}
	if len(search.Conditions) == 0 {
		return refuse("filter_metadata is required")
	}
	if req.Limit != nil {
		if search.Limit = *req.Limit; search.Limit < 0 || search.Limit > maxMetadataPageLimit {
			return refuse("limit must be between 0 and 100")
		}
	}
	if req.After != "" {
		id, err := uuid.Parse(req.After)
		if err != nil {
			return refuse("after must be a valid UUID")
		}
		search.After = id.String()
	}
	var apiErr *APIError
	if search.DocType, apiErr = validateDocType(req.FilterDocType); apiErr != nil {
		return domain.DocumentSearch{}, apiErr
	}
	search.Collection, apiErr = validateLabel("collection", req.Collection)
	return search, apiErr
}

// FindDocumentsHandler returns an HTTP handler for POST /documents/search, which
// finds and counts documents by their stored metadata within timeout.
func FindDocumentsHandler(cs domain.ChunkStore, timeout time.Duration, opts ...DocumentSearchOption) http.HandlerFunc {
	var options documentSearchOptions
	for _, opt := range opts {
		opt(&options)
	}
	if options.refused {
		return refusedSearchHandler(options.audit)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !isJSONRequest(r) {
			writeJSONError(r.Context(), w, http.StatusUnsupportedMediaType, "validation", "Content-Type must be application/json")
			return
		}
		var req DocumentSearchRequest
		if !decodeJSON(w, r, &req, 1<<20) {
			return
		}
		search, apiErr := req.search()
		if apiErr != nil {
			writeJSONError(r.Context(), w, http.StatusBadRequest, apiErr.Error, apiErr.Message)
			return
		}
		finder, ok := cs.(domain.DocumentFinder)
		if !ok {
			writeJSONError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "document search is unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		found, err := finder.FindDocuments(ctx, search)
		if err != nil {
			slog.Log(r.Context(), failureLevel(r.Context(), err), "search documents", "error", tracing.ErrorForTelemetry(r.Context(), err))
			if errors.Is(err, context.DeadlineExceeded) {
				writeJSONError(r.Context(), w, http.StatusGatewayTimeout, "timeout", "document search timed out; add a collection or a type")
				return
			}
			writeJSONError(r.Context(), w, http.StatusInternalServerError, "internal", "failed to search documents")
			return
		}
		writeFoundDocuments(r.Context(), w, found, documentSummaryProjection{metadata: search.IncludeMetadata})
	}
}

// writeFoundDocuments answers with the page and with the numbers of the whole search.
func writeFoundDocuments(ctx context.Context, w http.ResponseWriter, found domain.FoundDocuments, projection documentSummaryProjection) {
	documents := make([]any, len(found.Documents))
	for i, doc := range found.Documents {
		documents[i] = projection.body(doc)
	}
	var next *string
	if found.More {
		next = &found.Documents[len(found.Documents)-1].ID
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Documents    []any                    `json:"documents"`
		Count        int                      `json:"count"`
		Total        int                      `json:"total"`
		NotCompleted int                      `json:"not_completed"`
		Missing      []domain.MissingMetadata `json:"missing"`
		NextAfter    *string                  `json:"next_after"`
	}{documents, len(documents), found.Total, found.NotCompleted, found.Missing, next}); err != nil {
		slog.ErrorContext(ctx, "encode found documents", "error", tracing.ErrorForTelemetry(ctx, err))
	}
}

// refusedSearchHandler does not read the body. The audit log has no action of its
// own for a search, so the refusal counts as a listing.
func refusedSearchHandler(audit domain.SecurityAuditRecorder) http.HandlerFunc {
	now := clockOrDefault(nil)
	return func(w http.ResponseWriter, r *http.Request) {
		subject, ok := requireAuditedScopedSubject(w, r, now, audit, "document_list")
		if !ok {
			return
		}
		recordSecurityAuditBestEffort(r.Context(), audit, &subject, nil, "document_list", "deny", "metadata_unsupported", "", "")
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", filterGrantsMessage)
	}
}
