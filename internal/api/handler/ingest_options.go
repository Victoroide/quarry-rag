package handler

import (
	"context"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
)

type ingestOptions struct {
	maxPending            int
	extract               func(context.Context, extractor.FileType, []byte) (string, error)
	limiter               *extractor.Limiter
	extractWorkbook       func(context.Context, extractor.FileType, []byte) (string, domain.HiddenParts, error)
	extractMail           func(context.Context, []byte) (string, []domain.Attachment, error)
	extractPages          func(context.Context, []byte) (domain.PDFPages, error)
	pdfLayout             bool
	ocr                   bool
	pictureBytes          int64
	contentDedup          domain.ContentDedup
	fixturePrefix         string
	fixtureVectorIdentity string
	journal               domain.SourceUploadJournal
	owned                 bool
	audit                 domain.SecurityAuditRecorder
	scopedVectors         bool
	scans                 *storedScans
}

// WithScopedVectors lets the document store qualify the vectors of a new
// document by its incarnation. It states only that the vector backend can; the
// store selects the tagged format inside the admission transaction while it
// holds the database's activation marker, so no local setting of a replica can
// create an untagged document after activation, or a tagged one before it.
func WithScopedVectors() IngestOption {
	return func(opts *ingestOptions) { opts.scopedVectors = true }
}

// WithOwnedIngestion binds every upload to the verified principal in the
// request context. It requires a store that authorizes owners, private content
// identity and a handler guarded by the subject gate. AUTHZ_MODE=grants enables
// it.
func WithOwnedIngestion() IngestOption {
	return func(opts *ingestOptions) { opts.owned = true }
}

// WithIngestAudit records bounded security audit events for owned ingestion denials and failures.
func WithIngestAudit(recorder domain.SecurityAuditRecorder) IngestOption {
	return func(opts *ingestOptions) { opts.audit = recorder }
}

// WithEvaluationFixtures enables receipt-qualified admission for one staging prefix.
func WithEvaluationFixtures(prefix, vectorIdentity string) IngestOption {
	return func(opts *ingestOptions) {
		opts.fixturePrefix = prefix
		opts.fixtureVectorIdentity = vectorIdentity
	}
}

// WithMixedPDFOCR enables page-aware ingestion using the isolated PDF parser.
func WithMixedPDFOCR(extract func(context.Context, []byte) (domain.PDFPages, error)) IngestOption {
	return func(opts *ingestOptions) { opts.extractPages = extract }
}

// WithPDFLayout enables Textract layout and table extraction for PDF uploads.
func WithPDFLayout(enabled bool) IngestOption {
	return func(opts *ingestOptions) { opts.pdfLayout = enabled }
}

// WithOCR enables deferred text detection for image-only PDF uploads.
func WithOCR(enabled bool) IngestOption {
	return func(opts *ingestOptions) { opts.ocr = enabled }
}

// WithPictureByteLimit sets the most bytes of a PNG or JPEG picture that the text recognition takes, or 0 for no limit.
// Pictures are taken only with WithOCR.
func WithPictureByteLimit(limit int64) IngestOption {
	return func(opts *ingestOptions) { opts.pictureBytes = limit }
}

// IngestOption configures file extraction and upload admission.
type IngestOption func(*ingestOptions)

// WithContentDedup selects how new uploads participate in collection-wide matching.
func WithContentDedup(policy domain.ContentDedup) IngestOption {
	return func(opts *ingestOptions) {
		if policy != "" {
			opts.contentDedup = policy
		}
	}
}

// WithExtractor selects the function used to extract uploaded document text.
func WithExtractor(extract func(context.Context, extractor.FileType, []byte) (string, error)) IngestOption {
	return func(opts *ingestOptions) { opts.extract = extract }
}

// WithWorkbookExtractor selects the function used to extract uploaded workbooks, of the type xlsx or ods.
func WithWorkbookExtractor(extract func(context.Context, extractor.FileType, []byte) (string, domain.HiddenParts, error)) IngestOption {
	return func(opts *ingestOptions) { opts.extractWorkbook = extract }
}

// WithMailExtractor selects the function used to extract uploaded messages.
func WithMailExtractor(extract func(context.Context, []byte) (string, []domain.Attachment, error)) IngestOption {
	return func(opts *ingestOptions) { opts.extractMail = extract }
}

// WithUploadLimiter reserves an upload slot before reading multipart data.
func WithUploadLimiter(limiter *extractor.Limiter) IngestOption {
	return func(opts *ingestOptions) { opts.limiter = limiter }
}

// WithMaxPending sets the maximum admitted ingestion jobs across replicas.
func WithMaxPending(limit int) IngestOption {
	return func(opts *ingestOptions) {
		if limit > 0 {
			opts.maxPending = limit
		}
	}
}
