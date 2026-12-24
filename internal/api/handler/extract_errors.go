package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// errEmptyUpload marks an uploaded file with no bytes, which no format accepts.
var errEmptyUpload = errors.New("uploaded file is empty")

// resolveUploadType identifies the format of an upload. An empty file gets its
// own error, because the extractor can only call it an unsupported type.
func resolveUploadType(ctx context.Context, name string, data []byte) (extractor.FileType, context.Context, error) {
	ft, extractCtx, err := extractor.ResolveForExtraction(ctx, name, data)
	if err != nil && len(data) == 0 && errors.Is(err, extractor.ErrUnsupportedType) {
		err = fmt.Errorf("%w: %w", errEmptyUpload, err)
	}
	return ft, extractCtx, err
}

// writeExtractionError answers a failed extraction. A refusal of the file is the
// caller's mistake and is logged at the level of information; a failure of the
// service or of an unknown cause is logged as an error.
func writeExtractionError(w http.ResponseWriter, r *http.Request, err error) {
	level := slog.LevelInfo
	status, code, message := http.StatusUnprocessableEntity, "unparseable", "document could not be parsed"
	var invalidText *extractor.InvalidTextError
	var table *extractor.TableError
	switch {
	case extractionErrorIs(err, extractor.ErrTypeMismatch):
		status, code, message = http.StatusUnsupportedMediaType, "type_mismatch", "file extension does not match its content"
	case errors.Is(err, errEmptyUpload):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "file is empty"
	case errors.As(err, &invalidText):
		status, code = http.StatusUnsupportedMediaType, "unsupported_type"
		message = fmt.Sprintf("text is not valid UTF-8: the first byte that is not valid is at offset %d, counted from 0; convert the file to UTF-8, or to UTF-16 with a byte order mark", invalidText.Offset)
		if invalidText.Declared != "" {
			message = fmt.Sprintf("the page declares the encoding %s, and its byte at offset %d, counted from 0, cannot be read; pages are read as UTF-8, windows-1252 or ISO 8859-1; convert the page to UTF-8", invalidText.Declared, invalidText.Offset)
		}
	case errors.As(err, &table):
		code, message = "invalid_table", table.Error()
	case extractionErrorIs(err, extractor.ErrUnsupportedType):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "unsupported file type; accepted formats: "+strings.Join(domain.UploadFormatNames(), ", ")+"; text must be UTF-8 or BOM-marked UTF-16"
	case extractionErrorIs(err, extractor.ErrContentTooLarge):
		code, message = "too_large", "extracted text exceeds the size limit"
	case extractionErrorIs(err, extractor.ErrExtractionTimeout), extractionErrorIs(err, context.DeadlineExceeded):
		level = slog.LevelError
		code, message = "timeout", "document extraction exceeded the time limit"
	case extractionErrorIs(err, extractor.ErrNoText):
		code, message = "no_text", "document contains no readable text"
	case extractionErrorIs(err, extractor.ErrEncryptedDocument):
		code, message = "encrypted", "encrypted documents are not supported"
	case extractionErrorIs(err, extractor.ErrUnsupportedDocumentVersion):
		code, message = "unsupported_version", "document version is not supported"
	case extractionErrorIs(err, extractor.ErrExtractionUnavailable):
		level = slog.LevelError
		status, code, message = http.StatusServiceUnavailable, "unavailable", "document extraction is unavailable"
	default:
		level = slog.LevelError
	}
	slog.Log(r.Context(), level, "extract uploaded text", "error", tracing.ErrorForTelemetry(r.Context(), err))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}{"extraction", message, code}); err != nil {
		slog.ErrorContext(r.Context(), "encode extraction error", "error", tracing.ErrorForTelemetry(r.Context(), err))
	}
}

func extractionErrorIs(err, target error) bool {
	// The child protocol preserves error messages but not wrapped error identities.
	return errors.Is(err, target) || err.Error() == target.Error() || strings.HasSuffix(err.Error(), ": "+target.Error())
}
