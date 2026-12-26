package tracing

import (
	"context"
	"errors"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/extractor"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// WrapExtract traces extraction without recording document bytes or text.
func WrapExtract(inner func(context.Context, extractor.FileType, []byte) (string, error)) func(context.Context, extractor.FileType, []byte) (string, error) {
	return func(ctx context.Context, fileType extractor.FileType, data []byte) (string, error) {
		ctx, span := start(ctx, "extract "+string(fileType), "parser", trace.SpanKindInternal,
			attribute.String("quarry.extract.file_type", string(fileType)), attribute.Int("quarry.extract.bytes", len(data)))
		defer span.End()
		text, err := inner(ctx, fileType, data)
		RecordError(ctx, span, extractionError(ctx, err))
		return text, err
	}
}

// extractionError names the kind of a failed extraction. The text of a parser
// error can quote the document, so only content capture lets it onto a span.
func extractionError(ctx context.Context, err error) error {
	if err == nil || RedactIdentifiers(ctx) {
		return err
	}
	if ContentCapture(ctx) {
		return ShortError(err)
	}
	for _, kind := range []error{
		extractor.ErrTypeMismatch, extractor.ErrUnsupportedType, extractor.ErrNoText, extractor.ErrContentTooLarge,
		extractor.ErrEncryptedDocument, extractor.ErrUnsupportedDocumentVersion, extractor.ErrBusy,
		extractor.ErrExtractionTimeout, extractor.ErrExtractionUnavailable, context.DeadlineExceeded, context.Canceled,
	} {
		// The extraction process returns the text of an error without its identity.
		if errors.Is(err, kind) || strings.HasSuffix(err.Error(), kind.Error()) {
			return kind
		}
	}
	return extractor.ErrExtractionFailed
}

// maxErrorBytes bounds the text of a failed extraction in the log and on a span.
const maxErrorBytes = 1 << 10

// ShortError keeps the start of a longer error, which names the format, and its end, which names the cause.
func ShortError(err error) error {
	text := err.Error()
	if len(text) <= maxErrorBytes {
		return err
	}
	const end = maxErrorBytes / 4
	start := strings.ToValidUTF8(text[:maxErrorBytes-end-len(" … ")], "")
	return errors.New(start + " … " + strings.ToValidUTF8(text[len(text)-end:], ""))
}
