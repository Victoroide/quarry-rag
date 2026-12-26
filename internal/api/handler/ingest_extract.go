package handler

import (
	"bytes"
	"context"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// uploadText is the extraction result that admission needs.
type uploadText struct {
	text       string
	pdf        *domain.PDFExtraction
	ocrPending bool
	// scanPages is the number of pages of a scan whose file the store keeps.
	scanPages int
	hidden    *domain.HiddenParts // Of a workbook.
	// attachments are the files of a message, and nil for all else.
	attachments []domain.Attachment
}

// uploadFingerprint identifies the text of an uploaded file. The stored text of a table or a
// message can be that of a plain text file, which is cut in another way, so the two never count as equal.
func uploadFingerprint(collection string, ft extractor.FileType, text string) string {
	switch ft {
	case extractor.FileTypeCSV:
		text = "quarry.table.v1\x00" + text
	case extractor.FileTypeXLSX, extractor.FileTypeODS:
		text = "quarry.workbook.v1\x00" + text
	case extractor.FileTypeEML:
		text = "quarry.message.v1\x00" + text
	}
	return chunker.ScopedFingerprint(collection, text)
}

// extractUploadText parses one upload. A returned extraction error is not final
// when it only reports a PDF without text that deferred detection can read.
func extractUploadText(ctx context.Context, opts ingestOptions, ft extractor.FileType, data []byte) (uploadText, *APIError, error) {
	var out uploadText
	var text string
	var extractErr error
	switch {
	case ft == extractor.FileTypePDF && opts.pdfLayout && opts.extractPages == nil:
		extractErr = extractor.ErrExtractionUnavailable
	case ft == extractor.FileTypePDF && opts.extractPages != nil:
		out.pdf, text, extractErr = inspectPDFUpload(ctx, opts.extractPages, data, opts.pdfLayout)
	case ft == extractor.FileTypeText, ft == extractor.FileTypeCSV:
		extract := tracing.WrapExtract(func(ctx context.Context, ft extractor.FileType, data []byte) (string, error) {
			return extractor.New(ft).Extract(ctx, bytes.NewReader(data))
		})
		text, extractErr = extract(ctx, ft, data)
	case ft == extractor.FileTypeXLSX, ft == extractor.FileTypeODS:
		var hidden domain.HiddenParts
		text, extractErr = tracing.WrapExtract(func(ctx context.Context, ft extractor.FileType, data []byte) (text string, err error) {
			text, hidden, err = opts.extractWorkbook(ctx, ft, data)
			return text, err
		})(ctx, ft, data)
		out.hidden = &hidden
	case ft == extractor.FileTypeEML:
		out.attachments = []domain.Attachment{}
		text, extractErr = tracing.WrapExtract(func(ctx context.Context, _ extractor.FileType, data []byte) (string, error) {
			message, files, err := opts.extractMail(ctx, data)
			out.attachments = append(out.attachments, files...)
			return message, err
		})(ctx, ft, data)
	default:
		text, extractErr = opts.extract(ctx, ft, data)
	}
	out.ocrPending = extractErr != nil && opts.ocr && opts.extractPages == nil && ft == extractor.FileTypePDF && extractionErrorIs(extractErr, extractor.ErrNoText)
	if extractErr != nil && !out.ocrPending {
		return out, nil, extractErr
	}
	if out.ocrPending && opts.scans != nil {
		if out.scanPages, extractErr = opts.scans.pages(extractErr); extractErr != nil {
			return out, nil, extractErr
		}
	}
	text = strings.ReplaceAll(text, "\x00", "")
	if out.ocrPending || out.pdf != nil && out.pdf.Coverage == domain.PDFPending {
		text = ""
	} else if apiErr := validateIngestContent(text); apiErr != nil {
		return out, apiErr, nil
	}
	out.text = text
	return out, nil, nil
}
