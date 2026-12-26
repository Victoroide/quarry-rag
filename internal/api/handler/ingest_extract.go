package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	case extractor.IsPicture(ft):
		return pictureUpload(opts, data)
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

// errPictureWithoutOCR refuses a picture of a page while no text recognition is on.
var errPictureWithoutOCR = errors.New("pictures are read only with text recognition")

// pictureBytesError refuses a picture that is larger than text recognition takes.
type pictureBytesError struct{ limit int64 }

func (e *pictureBytesError) Error() string {
	return fmt.Sprintf("picture has more than %s", byteSize(e.limit))
}

// byteSize names a number of bytes, in megabytes when it is a whole number of them.
func byteSize(n int64) string {
	if n%(1<<20) == 0 {
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%d bytes", n)
}

// picturesTaken marks the refusal of a file by a server that also takes pictures of pages, so that the answer names them
// among the accepted formats.
type picturesTaken struct{ error }

func (e *picturesTaken) Unwrap() error { return e.error }

// acceptedFormats names the formats of an upload, with the pictures if text recognition takes them.
func acceptedFormats(err error) string {
	names := domain.UploadFormatNames()
	if errors.As(err, new(*picturesTaken)) {
		names = append(names, domain.PictureFormatNames()...)
	}
	return strings.Join(names, ", ")
}

// pictureUpload admits a picture of a page by its header. The picture waits for text recognition like a scanned PDF: it
// has no text of its own and is never decoded here.
func pictureUpload(opts ingestOptions, data []byte) (uploadText, *APIError, error) {
	info, err := extractor.ReadPicture(data)
	if !opts.ocr {
		switch {
		case err == nil:
			err = errPictureWithoutOCR
		case !errors.Is(err, extractor.ErrBigTIFF):
			err = extractor.ErrUnsupportedType // Text recognition would refuse the picture too.
		}
		return uploadText{}, nil, err
	}
	if err != nil {
		return uploadText{}, nil, err
	}
	if opts.pictureBytes > 0 && info.Type != extractor.FileTypeTIFF && int64(len(data)) > opts.pictureBytes {
		return uploadText{}, nil, &pictureBytesError{limit: opts.pictureBytes}
	}
	out := uploadText{ocrPending: true}
	if opts.scans != nil {
		out.scanPages = info.Pages
	}
	return out, nil, nil
}
