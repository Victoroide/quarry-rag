package handler

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/google/uuid"
)

// pathDocumentID returns the doc_id path value as a UUID, or writes 400 and
// reports false. Handlers use only the parsed UUID, so every spelling that
// uuid.Parse accepts names one document in stores, logs and responses.
func pathDocumentID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("doc_id"))
	if err != nil {
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "doc_id must be a valid UUID")
		return uuid.UUID{}, false
	}
	return id, true
}

func validateDocType(value string) (string, *APIError) {
	return validateLabel("document type", value)
}

func validateLabel(field, value string) (string, *APIError) {
	label, err := textutil.NormalizeLabel(value)
	if err != nil {
		return "", &APIError{Error: "validation", Message: field + " " + err.Error()}
	}
	return label, nil
}

const (
	maxMetadataBytes = 65536
	// JSON escaping can expand each byte sixfold.
	maxRawMetadataBytes = 6 * maxMetadataBytes
	metadataTooLarge    = "metadata exceeds maximum size of 65536 bytes"
	// maxFileNameBytes has room for 255 characters of four bytes.
	maxFileNameBytes = 1024
)

func validateFileName(name string) *APIError {
	if len(name) > maxFileNameBytes {
		return &APIError{Error: "validation", Message: "file name exceeds maximum size of 1024 bytes"}
	}
	// The database refuses such a name every time, which a retry cannot change.
	if !utf8.ValidString(name) {
		return &APIError{Error: "validation", Message: "file name must be valid UTF-8"}
	}
	return nil
}

// decodeFormMetadata decodes and checks the metadata field of an upload.
func decodeFormMetadata(raw string) (map[string]any, *APIError) {
	if len(raw) > maxRawMetadataBytes {
		return nil, &APIError{Error: "validation", Message: metadataTooLarge}
	}
	var metadata map[string]any
	err := walkJSONObject(strings.NewReader(raw), func(bool) {}, func(decoder *jsontext.Decoder, _, _ string) error { return skipJSONValue(decoder) })
	if errors.Is(err, errNotUTF8) {
		return nil, &APIError{Error: "validation", Message: inField("metadata", err).Error()}
	}
	if err != nil || unmarshalKeepingNumbers([]byte(raw), &metadata) != nil {
		return nil, &APIError{Error: "validation", Message: "metadata must be a JSON object without duplicate keys or trailing data"}
	}
	return metadata, validateMetadata(metadata)
}

func validateMetadata(metadata map[string]any) *APIError {
	data, err := json.Marshal(metadata)
	if err != nil {
		return &APIError{Error: "validation", Message: "metadata must be a JSON object"}
	}
	if len(data) > maxMetadataBytes {
		return &APIError{Error: "validation", Message: metadataTooLarge}
	}
	if !metadataWithinDepth(metadata, 1) {
		return &APIError{Error: "validation", Message: "metadata exceeds maximum nesting depth of 8"}
	}
	if metadataHasNUL(metadata) {
		return &APIError{Error: "validation", Message: "metadata must not contain NUL characters"}
	}
	// PostgreSQL stores a number with all its digits, so the size is that of
	// the text it keeps.
	excess, apiErr := metadataNumberExcess(metadata, 0)
	if apiErr != nil {
		return apiErr
	}
	if len(data)+excess > maxMetadataBytes {
		return &APIError{Error: "validation", Message: metadataTooLarge}
	}
	return nil
}

func metadataWithinDepth(value any, depth int) bool {
	switch v := value.(type) {
	case map[string]any:
		if depth > 8 {
			return false
		}
		for _, item := range v {
			if !metadataWithinDepth(item, depth+1) {
				return false
			}
		}
	case []any:
		if depth > 8 {
			return false
		}
		for _, item := range v {
			if !metadataWithinDepth(item, depth+1) {
				return false
			}
		}
	}
	return true
}

func metadataHasNUL(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case map[string]any:
		for key, item := range v {
			if strings.ContainsRune(key, 0) || metadataHasNUL(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if metadataHasNUL(item) {
				return true
			}
		}
	}
	return false
}

func effectiveMaxChunks(requested, configured int) int {
	if requested == 0 {
		return configured
	}
	return min(requested, configured)
}

// reservedMetadataKeys name ownership and index fields that only the server
// writes. Matching ignores case so a variant cannot shadow a server value.
var reservedMetadataKeys = map[string]struct{}{
	domain.VectorTenantKey: {}, domain.VectorRevisionKey: {}, domain.VectorAttemptKey: {}, domain.VectorIncarnationKey: {},
	"tenant": {}, "owner": {}, "owner_id": {}, "principal": {}, "principal_id": {},
	"incarnation": {}, "document_id": {}, "doc_id": {}, "collection": {}, "doc_type": {},
	"chunk_index": {}, "chunk_id": {}, "kind": {}, "quality": {}, "text": {}, "token_count": {}, "namespace": {},
	"pages": {}, "table_ids": {}, "row_ids": {},
}

func validateOwnedMetadata(metadata map[string]any) *APIError {
	for key := range metadata {
		if _, reserved := reservedMetadataKeys[strings.ToLower(key)]; reserved {
			return &APIError{Error: "validation", Message: "metadata contains a reserved field name"}
		}
	}
	return nil
}
