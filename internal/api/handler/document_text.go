package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	textDisabledMessage = "stored text is not served; the operator can enable it with DOCUMENT_TEXT_DOWNLOAD=true"
	textGrantsMessage   = "stored text is unavailable with AUTHZ_MODE=grants"
)

type documentTextOptions struct {
	enabled bool
	refused bool
	audit   domain.SecurityAuditRecorder
}

// DocumentTextOption customizes GET /documents/{doc_id}/text.
type DocumentTextOption func(*documentTextOptions)

// WithDocumentText serves stored text. Without it every request is refused.
func WithDocumentText(enabled bool) DocumentTextOption {
	return func(opts *documentTextOptions) { opts.enabled = enabled }
}

// WithoutScopedText refuses and records every request, for grants mode, in which
// a grant to read a document does not include its whole text.
func WithoutScopedText(recorder domain.SecurityAuditRecorder) DocumentTextOption {
	return func(opts *documentTextOptions) { opts.refused, opts.audit = true, recorder }
}

// DocumentTextHandler returns an HTTP handler for GET /documents/{doc_id}/text,
// which returns the stored text of a completed document. The text has at most
// domain.MaxContentBytes, so the answer is written in one piece. The ETag is the
// SHA-256 of the text.
func DocumentTextHandler(cs domain.ChunkStore, opts ...DocumentTextOption) http.HandlerFunc {
	var options documentTextOptions
	for _, opt := range opts {
		opt(&options)
	}
	if options.refused {
		return refusedTextHandler(options.audit)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !options.enabled {
			writeJSONError(r.Context(), w, http.StatusForbidden, "forbidden", textDisabledMessage)
			return
		}
		id, ok := pathDocumentID(w, r)
		if !ok {
			return
		}
		reader, ok := cs.(domain.DocumentTextReader)
		if !ok {
			writeJSONError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "stored text is unavailable")
			return
		}
		text, found, err := reader.ReadDocumentText(r.Context(), domain.DocumentID(id.String()))
		if err != nil {
			slog.Log(r.Context(), failureLevel(r.Context(), err), "read document text", "document_id", id, "error", tracing.ErrorForTelemetry(r.Context(), err))
			writeJSONError(r.Context(), w, http.StatusInternalServerError, "internal", "failed to look up document")
			return
		}
		if !found {
			writeJSONError(r.Context(), w, http.StatusNotFound, "not_found", "document not found")
			return
		}
		digest := sha256.Sum256([]byte(text.Content))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("ETag", `"`+hex.EncodeToString(digest[:])+`"`)
		w.Header().Set(incarnationHeaderName, text.Incarnation)
		w.Header().Set("Content-Length", strconv.Itoa(len(text.Content)))
		// net/http drops the body of an answer to HEAD.
		if _, err = io.WriteString(w, text.Content); err != nil {
			level := slog.LevelError
			if answerLost(r.Context(), err) {
				level = slog.LevelInfo
			}
			slog.Log(r.Context(), level, "write document text", "document_id", id, "error", tracing.ErrorForTelemetry(r.Context(), err))
		}
	}
}

// refusedTextHandler does not read the document. The audit log has no action of
// its own for text, so the refusal counts as a request for the original file.
func refusedTextHandler(audit domain.SecurityAuditRecorder) http.HandlerFunc {
	now := clockOrDefault(nil)
	return func(w http.ResponseWriter, r *http.Request) {
		subject, ok := requireAuditedScopedSubject(w, r, now, audit, "file_sign")
		if !ok {
			return
		}
		id, ok := pathDocumentID(w, r)
		if !ok {
			return
		}
		recordSecurityAuditBestEffort(r.Context(), audit, &subject, nil, "file_sign", "deny", "text_unsupported", id.String(), "")
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", textGrantsMessage)
	}
}
