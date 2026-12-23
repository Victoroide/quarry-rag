package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	// changeBodyLimit has room for the longest value of each field.
	changeBodyLimit = 1 << 20
	// changeTimeout leaves the store time to wait for several locks in turn and to
	// report that one was held.
	changeTimeout = 15 * time.Second
	maxNames      = 100

	changeGrantsMessage    = "metadata changes are unavailable with AUTHZ_MODE=grants"
	setMetadataTooLarge    = "set_metadata exceeds maximum size of 65536 bytes"
	removeMetadataTooLarge = "remove_metadata exceeds maximum size of 393216 bytes"
)

// serviceMetadataFields are the metadata fields that the service writes itself.
var serviceMetadataFields = [...]string{"doc_type", "source_file"}

var errChangedMetadataTooLarge = errors.New("the metadata after set_metadata and remove_metadata exceeds maximum size of 65536 bytes")

// DocumentChangeRequest is the PATCH /documents/{doc_id} request body. It has at
// least one field to set or one name to remove.
type DocumentChangeRequest struct {
	SetMetadata    map[string]any `json:"set_metadata,omitzero"`
	RemoveMetadata metadataNames  `json:"remove_metadata,omitempty"`
}

// DocumentChangeResponse is the PATCH /documents/{doc_id} response body, with the
// stored metadata after the change.
type DocumentChangeResponse struct {
	DocumentID  string          `json:"document_id"`
	Incarnation string          `json:"incarnation"`
	Metadata    json.RawMessage `json:"metadata"`
}

// metadataNames is a list of metadata fields. It decodes itself, because a null in
// a list of strings would otherwise name the field with the empty name.
type metadataNames []string

// UnmarshalJSON implements json.Unmarshaler. A refusal never repeats a name.
func (n *metadataNames) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*n = nil
		return nil
	}
	if !bytes.HasPrefix(data, []byte("[")) {
		return fieldError{"remove_metadata must be an array of strings"}
	}
	elements := jsonElements(data, maxNames)
	if len(elements) == 0 || len(elements) > maxNames {
		return fieldError{fmt.Sprintf("remove_metadata must have 1 to %d names; leave it out to remove nothing", maxNames)}
	}
	names := make(metadataNames, len(elements))
	for i, element := range elements {
		if element.Kind() != '"' || json.Unmarshal(element, &names[i]) != nil {
			return fieldError{"remove_metadata must be an array of strings"}
		}
	}
	*n = names
	return nil
}

func validateDocumentChange(req *DocumentChangeRequest) *APIError {
	refuse := func(message string) *APIError { return &APIError{Error: "validation", Message: message} }
	if len(req.SetMetadata) == 0 && len(req.RemoveMetadata) == 0 {
		return refuse("set_metadata or remove_metadata must name at least one field")
	}
	for _, name := range serviceMetadataFields {
		if _, set := req.SetMetadata[name]; set {
			return refuse("set_metadata must not name doc_type or source_file, which the service sets")
		}
		if slices.Contains(req.RemoveMetadata, name) {
			return refuse("remove_metadata must not name doc_type or source_file, which the service sets")
		}
	}
	for _, name := range req.RemoveMetadata {
		if strings.ContainsRune(name, 0) {
			return refuse("remove_metadata must not contain NUL characters")
		}
		if _, set := req.SetMetadata[name]; set {
			return refuse("set_metadata and remove_metadata must not name the same field")
		}
	}
	if apiErr := validateMetadata(req.SetMetadata); apiErr != nil {
		// Every refusal of an upload's metadata begins with the name of its field.
		return refuse("set_" + apiErr.Message)
	}
	return nil
}

// acceptChangedMetadata applies the size limit of an upload to the result of a
// change. An upload is measured before the service adds the document type, so a
// document at the limit can still be changed. Stored numbers have all their
// digits, so the text is the full size.
func acceptChangedMetadata(metadata map[string]any) error {
	delete(metadata, "doc_type")
	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	if len(data) > maxMetadataBytes {
		return errChangedMetadataTooLarge
	}
	return nil
}

type documentChangeOptions struct {
	refused bool
	audit   domain.SecurityAuditRecorder
	now     func() time.Time
}

// DocumentChangeOption customizes PATCH /documents/{doc_id}.
type DocumentChangeOption func(*documentChangeOptions)

// WithoutMetadataChanges refuses and records every request, for grants mode, in
// which no caller can read metadata either.
func WithoutMetadataChanges(recorder domain.SecurityAuditRecorder) DocumentChangeOption {
	return func(opts *documentChangeOptions) { opts.refused, opts.audit = true, recorder }
}

// ChangeDocumentHandler returns an HTTP handler for PATCH /documents/{doc_id},
// which changes the metadata of a stored document. Its text, chunks, vectors and
// incarnation stay as they are.
func ChangeDocumentHandler(cs domain.ChunkStore, opts ...DocumentChangeOption) http.HandlerFunc {
	var options documentChangeOptions
	for _, opt := range opts {
		opt(&options)
	}
	if options.refused {
		return refusedChangeHandler(options)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathDocumentID(w, r)
		if !ok {
			return
		}
		if !isJSONRequest(r) {
			writeJSONError(r.Context(), w, http.StatusUnsupportedMediaType, "validation", "Content-Type must be application/json")
			return
		}
		incarnation, _, valid := headerIncarnation(r.Header)
		if !valid {
			writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", invalidIncarnationHeader)
			return
		}
		var req DocumentChangeRequest
		release, ok := decodeInRoom(w, r, &req, changeBodyLimit, nil)
		if !ok {
			return
		}
		defer release()
		if apiErr := validateDocumentChange(&req); apiErr != nil {
			writeJSONError(r.Context(), w, http.StatusBadRequest, apiErr.Error, apiErr.Message)
			return
		}
		changer, ok := cs.(domain.DocumentMetadataChanger)
		if !ok {
			writeJSONError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "metadata changes are unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), changeTimeout)
		defer cancel()
		changed, err := changer.ChangeDocumentMetadata(ctx, domain.DocumentID(id.String()), domain.DocumentMetadataChange{
			Incarnation: incarnation, Set: req.SetMetadata, Remove: req.RemoveMetadata, Accept: acceptChangedMetadata,
		})
		if err != nil {
			writeChangeError(ctx, w, id.String(), err)
			return
		}
		if changed.Written {
			slog.InfoContext(ctx, "document metadata changed", "document_id", id, "set", len(req.SetMetadata), "removed", len(req.RemoveMetadata))
		}
		w.Header().Set("Content-Type", "application/json")
		if err = json.NewEncoder(w).Encode(DocumentChangeResponse{DocumentID: id.String(), Incarnation: changed.Incarnation, Metadata: changed.Metadata}); err != nil {
			slog.ErrorContext(ctx, "encode document change response", "error", tracing.ErrorForTelemetry(ctx, err))
		}
	}
}

func writeChangeError(ctx context.Context, w http.ResponseWriter, docID string, err error) {
	switch {
	case errors.Is(err, errChangedMetadataTooLarge):
		writeJSONError(ctx, w, http.StatusBadRequest, "validation", errChangedMetadataTooLarge.Error())
	case errors.Is(err, domain.ErrDocumentNotFound):
		writeJSONError(ctx, w, http.StatusNotFound, "not_found", "document not found")
	case errors.Is(err, domain.ErrDeletionPreconditionFailed):
		writeJSONError(ctx, w, http.StatusPreconditionFailed, "precondition", "document incarnation does not match the stored document")
	case errors.Is(err, domain.ErrDocumentDeletionOpen):
		writeJSONError(ctx, w, http.StatusConflict, "conflict", "document has an unfinished deletion")
	case errors.Is(err, domain.ErrWritersFrozen):
		writeFrozen(ctx, w)
	case errors.Is(err, domain.ErrDocumentBusy):
		w.Header().Set("Retry-After", "5")
		writeJSONError(ctx, w, http.StatusServiceUnavailable, "busy", "document is in use by another operation; retry the same request")
	default:
		slog.ErrorContext(ctx, "change document metadata", "document_id", docID, "error", tracing.ErrorForTelemetry(ctx, err))
		writeJSONError(ctx, w, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
	}
}

// refusedChangeHandler reads neither the body nor the document. The audit log has
// no action of its own for a change, so the refusal counts as an ingestion.
func refusedChangeHandler(options documentChangeOptions) http.HandlerFunc {
	now := clockOrDefault(options.now)
	return func(w http.ResponseWriter, r *http.Request) {
		subject, ok := requireAuditedScopedSubject(w, r, now, options.audit, "ingest")
		if !ok {
			return
		}
		id, ok := pathDocumentID(w, r)
		if !ok {
			return
		}
		recordSecurityAuditBestEffort(r.Context(), options.audit, &subject, nil, "ingest", "deny", "metadata_change_unsupported", id.String(), "")
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", changeGrantsMessage)
	}
}
