package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// errEmptyUpload marks an uploaded file with no bytes, which no format accepts.
var errEmptyUpload = errors.New("uploaded file is empty")

// uploadEncoding returns the encoding that the form names for the file, or nothing.
func uploadEncoding(form *multipart.Form) (string, *APIError) {
	encoding, _, apiErr := formField(form, "encoding")
	if apiErr == nil && encoding != "" && !extractor.KnownEncoding(encoding) {
		apiErr = &APIError{Error: "validation", Message: "encoding must be utf-8 or windows-1252"}
	}
	return encoding, apiErr
}

// resolveUploadType identifies the format of an upload. An empty file gets its
// own error, because the extractor can only call it an unsupported type.
func resolveUploadType(ctx context.Context, name string, data []byte, encoding string, pictures bool) (extractor.FileType, context.Context, error) {
	ft, extractCtx, err := extractor.ResolveEncoded(ctx, name, data, encoding)
	if err != nil && len(data) == 0 && errors.Is(err, extractor.ErrUnsupportedType) {
		err = fmt.Errorf("%w: %w", errEmptyUpload, err)
	}
	if err != nil && pictures {
		err = &picturesTaken{err}
	}
	return ft, extractCtx, err
}

// writeExtractionError answers a failed extraction. A refusal of the file is the
// caller's mistake and is logged at the level of information; a failure of the
// service or of an unknown cause is logged as an error.
func writeExtractionError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, extractor.ErrEncodingNotRead) {
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", "encoding applies only to plain text, Markdown, CSV and TSV files; an HTML page declares its own")
		return
	}
	level := slog.LevelInfo
	status, code, message := http.StatusUnprocessableEntity, "unparseable", "document could not be parsed"
	var invalidText *extractor.InvalidTextError
	var table *extractor.TableError
	var coded *extractor.CodedFileError
	var pictureBytes *pictureBytesError
	switch {
	case extractionErrorIs(err, extractor.ErrTypeMismatch):
		status, code, message = http.StatusUnsupportedMediaType, "type_mismatch", "file extension does not match its content"
	case errors.Is(err, errEmptyUpload):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "file is empty"
	case errors.As(err, &invalidText):
		status, code = http.StatusUnsupportedMediaType, "unsupported_type"
		message = fmt.Sprintf("text is not valid UTF-8: the first byte that is not valid is at offset %d, counted from 0; convert the file to UTF-8, or to UTF-16 with a byte order mark; a text or table in windows-1252 is also read when the form field encoding names it", invalidText.Offset)
		if invalidText.Named != "" {
			message = fmt.Sprintf("the byte at offset %d, counted from 0, has no meaning in the named encoding %s", invalidText.Offset, invalidText.Named)
		}
		if invalidText.Page {
			message = fmt.Sprintf("text is not valid UTF-8: the first byte that is not valid is at offset %d, counted from 0; convert the page to UTF-8, or declare windows-1252 in a meta element that ends within the first 1,024 bytes", invalidText.Offset)
		}
		if invalidText.Declared != "" {
			message = fmt.Sprintf("the page declares the encoding %s, and its byte at offset %d, counted from 0, cannot be read; pages are read as UTF-8, windows-1252 or ISO 8859-1; convert the page to UTF-8", invalidText.Declared, invalidText.Offset)
		}
	case errors.Is(err, extractor.ErrEncodingContradicted):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "the byte order mark of the file contradicts the named encoding; leave out the form field encoding"
	case errors.As(err, &table):
		code, message = "invalid_table", table.Error()
	case errors.As(err, &coded):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", codedFileMessage(coded.Format, acceptedFormats(err))
	case errors.Is(err, errPictureWithoutOCR):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "pictures of pages are read only with text recognition: set OCR_PROVIDER to tika or textract"
	case errors.Is(err, extractor.ErrBigTIFF):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "unsupported file type: BigTIFF; save the picture as a TIFF, PNG or JPEG file, or as a PDF"
	case errors.Is(err, extractor.ErrPictureTooLarge):
		code, message = "too_large", fmt.Sprintf("picture has more than %d pixels or more than %d pixels on one side", extractor.MaxPicturePixels, extractor.MaxPictureSide)
	case errors.As(err, &pictureBytes):
		code, message = "too_large", "with OCR_PROVIDER=textract a PNG or JPEG picture has at most "+byteSize(pictureBytes.limit)
	case errors.Is(err, extractor.ErrPicturePages):
		code, message = "ocr_page_limit", "a picture with several pages cannot be read: save the TIFF file as a PDF"
	case errors.Is(err, extractor.ErrPictureUnreadable):
		message = "the header of the picture cannot be read or does not say its size"
	case extractionErrorIs(err, extractor.ErrUnsupportedType):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_type", "unsupported file type; accepted formats: "+acceptedFormats(err)+"; text must be UTF-8 or BOM-marked UTF-16"
	case extractionErrorIs(err, extractor.ErrContentTooLarge):
		code, message = "too_large", "extracted text exceeds the size limit"
	case extractionErrorIs(err, extractor.ErrExtractionTimeout), extractionErrorIs(err, context.DeadlineExceeded):
		level = slog.LevelError
		code, message = "timeout", "document extraction exceeded the time limit"
	case errors.Is(err, errScanPages):
		code, message = "ocr_page_limit", "scanned document has too many pages, or its number of pages cannot be read"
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
	slog.Log(r.Context(), level, "extract uploaded text", "error", tracing.ShortError(tracing.ErrorForTelemetry(r.Context(), err)))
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

// codedFileMessage says what to do with a file of a coded format, whose stored text
// would be mostly control codes, encoded pictures or many messages in one document.
func codedFileMessage(format extractor.CodedFormat, accepted string) string {
	var advice string
	switch format {
	case extractor.CodedRTF:
		advice = "an RTF file would be stored with its control codes; save it as DOCX or as plain text and upload that"
	case extractor.CodedPostScript:
		advice = "a PostScript file holds drawing commands, not text; upload the document it was made from, or a PDF"
	case extractor.CodedWebArchive:
		advice = "a web archive holds its pictures as coded text; save the page as HTML without its pictures and upload that"
	case extractor.CodedMailbox:
		advice = "a mailbox holds many messages and their attached files as one document; upload each message as an EML file, and each attached document on its own"
	case extractor.CodedOldWorkbook:
		advice = "an XLS file is not read, and a table saved with that name loses the names of its columns; save it as XLSX, or as CSV or TSV"
	case extractor.CodedFlatODF:
		advice = "an OpenDocument file in one XML part would be stored with its markup and coded pictures; save it as ODT or ODS"
	}
	return "unsupported file type: " + advice + "; accepted formats: " + accepted
}

func extractionErrorIs(err, target error) bool {
	// The child protocol preserves error messages but not wrapped error identities.
	return errors.Is(err, target) || err.Error() == target.Error() || strings.HasSuffix(err.Error(), ": "+target.Error())
}
