package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
)

func listDocumentSummaries(w http.ResponseWriter, r *http.Request, lister domain.DocumentLister, query url.Values, collection string, projection documentSummaryProjection) {
	scoped, ok := lister.(domain.CollectionDocumentLister)
	if collection != "" && !ok {
		writeJSONError(r.Context(), w, http.StatusInternalServerError, "internal", "collection filtering is unavailable")
		return
	}

	if !query.Has("limit") && !query.Has("after") {
		streamDocumentSummaries(w, r, lister, scoped, collection, projection)
		return
	}
	limit, ok := pageLimit(query, 1000)
	if !ok {
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "limit must be between 1 and 1000")
		return
	}
	after := ""
	if query.Has("after") {
		id, parseErr := uuid.Parse(query.Get("after"))
		if parseErr != nil || len(query["after"]) != 1 {
			writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "after must be a valid UUID")
			return
		}
		after = id.String()
	}
	var docs []domain.DocumentSummary
	var err error
	if collection != "" {
		docs, err = scoped.ListDocumentsPageInCollection(r.Context(), after, limit, collection)
	} else {
		docs, err = lister.ListDocumentsPage(r.Context(), after, limit)
	}
	if err != nil {
		slog.Log(r.Context(), failureLevel(r.Context(), err), "list documents page", "error", tracing.ErrorForTelemetry(r.Context(), err))
		writeJSONError(r.Context(), w, http.StatusInternalServerError, "internal", "failed to list documents")
		return
	}
	var next *string
	// A metadata page can hold fewer documents than the limit without being the last.
	if len(docs) == limit || (projection.metadata && len(docs) > 0) {
		next = &docs[len(docs)-1].ID
	}
	documents := make([]any, 0, len(docs))
	for _, doc := range docs {
		if projection.selects(doc) {
			documents = append(documents, projection.body(doc))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Documents []any   `json:"documents"`
		Count     int     `json:"count"`
		NextAfter *string `json:"next_after"`
	}{documents, len(documents), next}); err != nil {
		slog.ErrorContext(r.Context(), "encode document list", "error", tracing.ErrorForTelemetry(r.Context(), err))
	}
}

func streamDocumentSummaries(w http.ResponseWriter, r *http.Request, lister domain.DocumentLister, scoped domain.CollectionDocumentLister, collection string, projection documentSummaryProjection) {
	count := 0
	started := false
	var writeErr error
	visit := func(doc domain.DocumentSummary) error {
		if !projection.selects(doc) {
			return nil
		}
		encoded, err := json.Marshal(projection.body(doc))
		if err != nil {
			return err
		}
		prefix := ","
		if !started {
			w.Header().Set("Content-Type", "application/json")
			started = true
			prefix = `{"documents":[`
		}
		if _, writeErr = io.WriteString(w, prefix); writeErr != nil {
			return writeErr
		}
		if _, writeErr = w.Write(encoded); writeErr != nil {
			return writeErr
		}
		count++
		return nil
	}
	var err error
	if collection != "" {
		err = scoped.StreamDocumentsInCollection(r.Context(), collection, visit)
	} else {
		err = lister.StreamDocuments(r.Context(), visit)
	}
	if err != nil {
		level := failureLevel(r.Context(), err)
		if errors.Is(err, writeErr) && answerLost(r.Context(), writeErr) {
			level = slog.LevelInfo
		}
		slog.Log(r.Context(), level, "stream documents", "error", tracing.ErrorForTelemetry(r.Context(), err))
		if !started {
			writeJSONError(r.Context(), w, http.StatusInternalServerError, "internal", "failed to list documents")
		}
		return
	}
	if !started {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"documents":[`); err != nil {
			slog.ErrorContext(r.Context(), "encode document list", "error", tracing.ErrorForTelemetry(r.Context(), err))
			return
		}
	}
	if _, err := fmt.Fprintf(w, `],"count":%d}`+"\n", count); err != nil {
		slog.ErrorContext(r.Context(), "encode document list", "error", tracing.ErrorForTelemetry(r.Context(), err))
	}
}

func pageLimit(query url.Values, maximum int) (int, bool) {
	limit, err := strconv.Atoi(query.Get("limit"))
	return limit, err == nil && limit >= 1 && limit <= maximum && len(query["limit"]) == 1
}

func listingCollection(query url.Values) (string, *APIError) {
	if len(query["collection"]) > 1 {
		return "", &APIError{Error: "validation", Message: "collection must occur at most once"}
	}
	return validateLabel("collection", query.Get("collection"))
}

func scopedListDocumentsHandler(cs domain.ChunkStore, opts documentListOptions) http.HandlerFunc {
	now := clockOrDefault(opts.now)
	batchSize := opts.streamBatchSize
	if batchSize <= 0 {
		batchSize = defaultScopedStreamBatchSize
	}
	return func(w http.ResponseWriter, r *http.Request) {
		subject, ok := requireAuditedScopedSubject(w, r, now, opts.audit, "document_list")
		if !ok {
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "invalid query parameters")
			return
		}
		collection, apiErr := listingCollection(query)
		if apiErr != nil {
			writeJSONError(r.Context(), w, http.StatusBadRequest, apiErr.Error, apiErr.Message)
			return
		}
		projection := documentSummaryOptions(query)
		if projection.outdatedOnly, apiErr = outdatedExtractionFilter(query); apiErr != nil {
			writeJSONError(r.Context(), w, http.StatusBadRequest, apiErr.Error, apiErr.Message)
			return
		}
		if projection.metadata {
			recordSecurityAuditBestEffort(r.Context(), opts.audit, &subject, nil, "document_list", "deny", "metadata_unsupported", "", "")
			writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", metadataGrantsMessage)
			return
		}
		lister, capable := selectScopedLister(cs, projection)
		if !capable {
			recordSecurityAuditBestEffort(r.Context(), opts.audit, &subject, nil, "document_list", "error", "inventory_unavailable", "", "")
			writeJSONError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "document inventory is unavailable")
			return
		}
		if !query.Has("limit") && !query.Has("after") {
			streamScopedDocumentSummaries(w, r, lister, subject, now, batchSize, collection, projection, opts.audit)
			return
		}
		limit, ok := pageLimit(query, 1000)
		if !ok {
			writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "limit must be between 1 and 1000")
			return
		}
		after := ""
		if query.Has("after") {
			id, parseErr := uuid.Parse(query.Get("after"))
			if parseErr != nil || len(query["after"]) != 1 {
				writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "after must be a valid UUID")
				return
			}
			after = id.String()
		}
		page, fetchErr := fetchVerifiedScopedPage(r.Context(), lister, subject, now, after, limit, collection, projection.incarnation)
		if fetchErr != nil {
			if fetchErr.cause != nil {
				slog.Log(r.Context(), failureLevel(r.Context(), fetchErr.cause), "list scoped documents page", "error", tracing.ErrorForTelemetry(r.Context(), fetchErr.cause))
			}
			recordSecurityAuditBestEffort(r.Context(), opts.audit, &subject, nil, "document_list", statusAuditOutcome(fetchErr.status), fetchErr.auditReason(), "", "")
			writeJSONError(r.Context(), w, fetchErr.status, fetchErr.errCode, fetchErr.message)
			return
		}
		rev := page.CatalogRevision
		if !requireAuditedAllow(r.Context(), w, opts.audit, &subject, &rev, "document_list", "authorized", "", "") {
			return
		}
		if refusal := checkTrust(subject, now); refusal != nil {
			refusal.refuse(r.Context(), w, opts.audit, &subject, "document_list", "", "")
			return
		}
		var next *string
		if len(page.Documents) == limit {
			next = &page.Documents[len(page.Documents)-1].ID
		}
		documents := make([]any, 0, len(page.Documents))
		for _, doc := range page.Documents {
			if projection.selects(doc) {
				documents = append(documents, projection.body(redactScopedSummary(doc)))
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(struct {
			Documents []any   `json:"documents"`
			Count     int     `json:"count"`
			NextAfter *string `json:"next_after"`
		}{documents, len(documents), next}); err != nil {
			slog.ErrorContext(r.Context(), "encode scoped document list", "error", tracing.ErrorForTelemetry(r.Context(), err))
		}
	}
}

func streamScopedDocumentSummaries(
	w http.ResponseWriter,
	r *http.Request,
	lister domain.ScopedDocumentLister,
	subject middleware.VerifiedSubject,
	now func() time.Time,
	batchSize int,
	collection string,
	projection documentSummaryProjection,
	audit domain.SecurityAuditRecorder,
) {
	after := ""
	count := 0
	started := false
	var streamRevision int64
	// refuse ends the listing with one record. A started listing stays incomplete.
	refuse := func(ctx context.Context, failure *scopedFetchError) {
		if failure.cause != nil {
			slog.Log(ctx, failureLevel(ctx, failure.cause), "stream scoped documents", "error", tracing.ErrorForTelemetry(ctx, failure.cause))
		}
		recordSecurityAuditBestEffort(ctx, audit, &subject, nil, "document_list", statusAuditOutcome(failure.status), failure.auditReason(), "", "")
		if !started {
			writeJSONError(ctx, w, failure.status, failure.errCode, failure.message)
		}
	}
	// live reports whether the answer may go on. A client that left is not refused.
	live := func(ctx context.Context) bool {
		ended := ctx.Err()
		switch {
		case errors.Is(ended, context.Canceled):
		case !subject.ValidAt(now()):
			refuse(ctx, scopedCredentialExpired())
		case ended != nil:
			refuse(ctx, scopedStoreFailure(ended, subject, now(), "failed to list documents"))
		default:
			return true
		}
		return false
	}
	for {
		if !live(r.Context()) {
			return
		}
		page, fetchErr := fetchVerifiedScopedPage(r.Context(), lister, subject, now, after, batchSize, collection, projection.incarnation)
		if fetchErr != nil {
			refuse(r.Context(), fetchErr)
			return
		}
		if started && page.Revision != streamRevision {
			rev := page.CatalogRevision
			recordSecurityAuditBestEffort(r.Context(), audit, &subject, &rev, "document_list", "deny", "policy_changed", "", "")
			return
		}
		if !started {
			rev := page.CatalogRevision
			if !requireAuditedAllow(r.Context(), w, audit, &subject, &rev, "document_list", "authorized", "", "") {
				return
			}
			if refusal := checkTrust(subject, now); refusal != nil {
				refuse(r.Context(), trustFetchError(refusal))
				return
			}
			streamRevision = page.Revision
		}
		if len(page.Documents) == 0 {
			break
		}
		for _, doc := range page.Documents {
			if !live(r.Context()) {
				return
			}
			if !projection.selects(doc) {
				// The first examined document starts the answer, also without being part of
				// it: the listing is audited once and ends when the policy changes.
				if !started {
					w.Header().Set("Content-Type", "application/json")
					started = true
					if _, err := io.WriteString(w, `{"documents":[`); err != nil {
						return
					}
				}
				continue
			}
			encoded, err := json.Marshal(projection.body(redactScopedSummary(doc)))
			if err != nil {
				slog.ErrorContext(r.Context(), "encode scoped document summary", "error", tracing.ErrorForTelemetry(r.Context(), err))
				if !started {
					writeJSONError(r.Context(), w, http.StatusInternalServerError, "internal", "failed to list documents")
				}
				return
			}
			prefix := ""
			switch {
			case !started:
				w.Header().Set("Content-Type", "application/json")
				started = true
				prefix = `{"documents":[`
			case count > 0:
				prefix = ","
			}
			if _, err := io.WriteString(w, prefix); err != nil {
				return
			}
			if _, err := w.Write(encoded); err != nil {
				return
			}
			count++
		}
		if len(page.Documents) < batchSize {
			break
		}
		after = page.Documents[len(page.Documents)-1].ID
	}
	if !live(r.Context()) {
		return
	}
	if !started {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"documents":[`); err != nil {
			slog.ErrorContext(r.Context(), "encode scoped document list", "error", tracing.ErrorForTelemetry(r.Context(), err))
			return
		}
	}
	if _, err := fmt.Fprintf(w, `],"count":%d}`+"\n", count); err != nil {
		slog.ErrorContext(r.Context(), "encode scoped document list", "error", tracing.ErrorForTelemetry(r.Context(), err))
	}
}
