package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"golang.org/x/sync/semaphore"
)

// ObjectStore stores and removes original uploaded files.
type ObjectStore interface {
	Upload(context.Context, string, string, string, extractor.FileType, io.Reader) (string, error)
	Delete(context.Context, string) error
}

// JSON escaping can expand each content byte sixfold; reserve room for metadata.
const ingestJSONBodyLimit = 6*domain.MaxContentBytes + 2<<20

const (
	// maxIngestValueBytes bounds the values of complete JSON bodies until their
	// requests are answered. It has room for 64 documents of the largest size, or
	// for more than 600 of 100 KB, and for any single request.
	maxIngestValueBytes = 64 << 20
	ingestQueueTimeout  = 5 * time.Second
)

// ingestValues counts for every route of the process that reads metadata.
var ingestValues = semaphore.NewWeighted(maxIngestValueBytes)

// decodeIngest reads the JSON body of an ingestion as decodeInRoom does.
func decodeIngest(rw http.ResponseWriter, r *http.Request, req *IngestRequest, expired func() bool) (release func(), ok bool) {
	return decodeInRoom(rw, r, req, ingestJSONBodyLimit, expired)
}

// decodeInRoom reads a JSON body into dst and reserves room for its values. It
// writes the refusal and reports false, or returns the function that frees the
// room. expired can answer first when the credential ended the wait; it is nil in
// service mode.
func decodeInRoom(rw http.ResponseWriter, r *http.Request, dst any, limit int64, expired func() bool) (release func(), ok bool) {
	release = func() {}
	defer func() {
		if !ok {
			release()
		}
	}()
	ok = decodeAdmittedJSON(rw, r, dst, limit, func(ctx context.Context, size int64) bool {
		size = min(size, maxIngestValueBytes)
		wait, cancel := context.WithTimeout(ctx, ingestQueueTimeout)
		defer cancel()
		if ingestValues.Acquire(wait, size) != nil {
			if expired != nil && expired() {
				return false
			}
			rw.Header().Set("Retry-After", "5")
			writeJSONError(ctx, rw, http.StatusServiceUnavailable, "busy", "too many concurrent ingestion requests")
			return false
		}
		release = func() { ingestValues.Release(size) }
		return true
	})
	return release, ok
}

// IngestRequest is the POST /ingest request body.
//
// DocumentID is optional. The ingest policy determines the ID for omitted
// values. A supplied value must be a UUID.
type IngestRequest struct {
	DocumentID string         `json:"document_id,omitempty"`
	Content    string         `json:"content"`
	Metadata   map[string]any `json:"metadata,omitzero"`
	DocType    string         `json:"doc_type,omitempty"`
	Collection string         `json:"collection,omitempty"`
}

// IngestResponse is the POST /ingest response body.
type IngestResponse struct {
	DocumentID string `json:"document_id"`
	Status     string `json:"status"`
	// Hidden is set for a workbook.
	Hidden *domain.HiddenParts `json:"hidden,omitempty"`
	// Attachments is set for a message, also if it carries no file.
	Attachments []domain.Attachment `json:"attachments,omitzero"`
}

func validateIngestRequest(req *IngestRequest) *APIError {
	if apiErr := validateIngestContent(req.Content); apiErr != nil {
		return apiErr
	}
	return validateIngestFields(req)
}

func validateIngestContent(content string) *APIError {
	if strings.TrimSpace(content) == "" {
		return &APIError{Error: "validation", Message: "content is required"}
	}
	if len(content) > domain.MaxContentBytes {
		return &APIError{Error: "validation", Message: "content exceeds maximum length of 1000000 bytes"}
	}
	return nil
}

func validateIngestFields(req *IngestRequest) *APIError {
	var apiErr *APIError
	req.DocType, apiErr = validateDocType(req.DocType)
	if apiErr != nil {
		return apiErr
	}
	req.Collection, apiErr = validateLabel("collection", req.Collection)
	if apiErr != nil {
		return apiErr
	}
	return validateMetadata(req.Metadata)
}

// IngestHandler returns an HTTP handler for POST /ingest.
// Supports two content types:
//   - application/json: existing JSON body with "content" field
//   - multipart/form-data: file upload with text extraction
func IngestHandler(wk *worker.Worker, cs domain.ChunkStore, s3Client ObjectStore, maxUploadBytes int64, opts ...IngestOption) http.HandlerFunc {
	options := ingestOptions{maxPending: 1000, contentDedup: domain.ContentDedupCollection, extract: tracing.WrapExtract(func(ctx context.Context, ft extractor.FileType, data []byte) (string, error) {
		return extractor.New(ft).Extract(ctx, bytes.NewReader(data))
	}), extractWorkbook: func(ctx context.Context, ft extractor.FileType, data []byte) (string, domain.HiddenParts, error) {
		return extractor.ExtractSheets(ctx, ft, bytes.NewReader(data))
	}, extractMail: extractor.ExtractMail}
	for _, opt := range opts {
		opt(&options)
	}
	if options.owned {
		return ownedIngestHandler(wk, cs, s3Client, maxUploadBytes, options)
	}
	return func(rw http.ResponseWriter, r *http.Request) {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err == nil && mediaType == "multipart/form-data" {
			if len(r.Header.Values(evaluation.ReceiptHeader)) != 0 {
				fixtureUnavailable(r.Context(), rw)
				return
			}
			handleFileIngest(rw, r, wk, cs, s3Client, maxUploadBytes, options)
			return
		}
		handleJSONIngest(rw, r, wk, cs, options)
	}
}

func handleJSONIngest(rw http.ResponseWriter, r *http.Request, wk *worker.Worker, cs domain.ChunkStore, opts ingestOptions) {
	if !isJSONRequest(r) {
		writeJSONError(r.Context(), rw, http.StatusUnsupportedMediaType, "validation", "Content-Type must be application/json or multipart/form-data")
		return
	}
	var req IngestRequest
	release, ok := decodeIngest(rw, r, &req, nil)
	if !ok {
		return
	}
	defer release()

	req.Content = strings.ReplaceAll(req.Content, "\x00", "")
	if apiErr := validateIngestRequest(&req); apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}

	docID, ok := ingestDocumentID(r.Context(), rw, req.DocumentID)
	if !ok {
		return
	}
	var receipt string
	if len(r.Header.Values(evaluation.ReceiptHeader)) != 0 {
		ns, supplied, fixture, valid := fixtureRequest(r, opts.fixturePrefix, docID)
		if _, supported := cs.(domain.EvaluationFixtureStore); !valid || !supported || opts.fixtureVectorIdentity == "" ||
			req.Collection != ns.Collection(fixture.Distractor) || req.Content != fixture.Text {
			fixtureUnavailable(r.Context(), rw)
			return
		}
		receipt = supplied
	}
	_, _ = acceptIngest(rw, r, wk, cs, domain.AcceptRequest{
		Document:                 domain.Document{ID: domain.DocumentID(docID), Content: req.Content, Metadata: req.Metadata},
		CallerSupplied:           req.DocumentID != "",
		Fingerprint:              chunker.ScopedFingerprint(req.Collection, req.Content),
		DocType:                  req.DocType,
		Collection:               req.Collection,
		ContentDedup:             opts.contentDedup,
		MaxPending:               opts.maxPending,
		EvaluationReceipt:        receipt,
		EvaluationVectorIdentity: opts.fixtureVectorIdentity,
		SupportsScopedVectors:    opts.scopedVectors,
	})
}

func handleFileIngest(rw http.ResponseWriter, r *http.Request, wk *worker.Worker, cs domain.ChunkStore, s3Client ObjectStore, maxUploadBytes int64, opts ingestOptions) {
	if !uploadQueryValid(rw, r) {
		return
	}
	if opts.limiter != nil {
		release, err := opts.limiter.Acquire(r.Context())
		if err != nil {
			rw.Header().Set("Retry-After", "5")
			writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "busy", "too many concurrent uploads")
			return
		}
		defer release()
	}
	defer func(ctx context.Context) {
		if r.MultipartForm != nil {
			if err := r.MultipartForm.RemoveAll(); err != nil {
				slog.WarnContext(ctx, "remove multipart temporary files", "error", tracing.ErrorForTelemetry(ctx, err))
			}
		}
	}(r.Context())
	header, ok := readUploadFile(rw, r, maxUploadBytes)
	if !ok {
		return
	}
	file, err := header.Open()
	if err != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "failed to read file")
		return
	}
	defer func(ctx context.Context) {
		if closeErr := file.Close(); closeErr != nil {
			slog.WarnContext(ctx, "close uploaded file", "error", tracing.ErrorForTelemetry(ctx, closeErr))
		}
	}(r.Context())

	// Read the entire file into memory for extraction and S3 upload.
	fileData, err := io.ReadAll(file)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(r.Context(), rw, http.StatusRequestEntityTooLarge, "validation", "request body exceeds maximum upload size")
			return
		}
		writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "failed to read file")
		return
	}

	encoding, apiErr := uploadEncoding(r.MultipartForm)
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	ft, extractCtx, err := resolveUploadType(r.Context(), header.Filename, fileData, encoding, opts.ocr)
	if err != nil {
		writeExtractionError(rw, r, err)
		return
	}

	suppliedID, _, apiErr := formField(r.MultipartForm, "document_id")
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	docID, ok := ingestDocumentID(r.Context(), rw, suppliedID)
	if !ok {
		return
	}
	formDocType, _, apiErr := formField(r.MultipartForm, "doc_type")
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	ftStr, fileName := string(ft), header.Filename
	metadata := make(map[string]any)
	rawMetadata, present, apiErr := formField(r.MultipartForm, "metadata")
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	if present {
		metadata, apiErr = decodeFormMetadata(rawMetadata)
		if apiErr != nil {
			writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
			return
		}
	}
	metadata["source_file"] = fileName
	collection, _, apiErr := formField(r.MultipartForm, "collection")
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	req := IngestRequest{DocType: formDocType, Collection: collection, Metadata: metadata}
	if apiErr := validateIngestFields(&req); apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	formDocType = req.DocType
	acceptReq := domain.AcceptRequest{
		Document:              domain.Document{ID: domain.DocumentID(docID), Metadata: metadata, FileName: &fileName, FileType: &ftStr, TextSource: "parser"},
		CallerSupplied:        suppliedID != "",
		DocType:               formDocType,
		Collection:            req.Collection,
		ContentDedup:          opts.contentDedup,
		MaxPending:            opts.maxPending,
		SupportsScopedVectors: opts.scopedVectors,
	}
	if ft == extractor.FileTypePDF && (acceptReq.CallerSupplied || opts.extractPages != nil || opts.pdfLayout) {
		setPDFOriginalFingerprints(&acceptReq, fileData, activePDFProfile(opts))
		if (acceptReq.CallerSupplied || acceptReq.ContentDedup == domain.ContentDedupCollection) &&
			acceptExistingPDFUpload(rw, r, wk, cs, opts, fileData, acceptReq) {
			return
		}
	}

	upload, uploadErr, extractErr := extractUploadText(extractCtx, opts, ft, fileData)
	if extractErr != nil {
		writeExtractionError(rw, r, extractErr)
		return
	}
	if uploadErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, uploadErr.Error, uploadErr.Message)
		return
	}
	text, ocrPending, pdfExtraction := upload.text, upload.ocrPending, upload.pdf
	acceptReq.Document.Content, acceptReq.Hidden, acceptReq.Attachments = text, upload.hidden, upload.attachments
	keepsScan := ocrPending && opts.scans != nil
	acceptReq.RequireSource = s3Client != nil || ocrPending && !keepsScan || pdfExtraction != nil
	if ocrPending {
		acceptReq.Document.TextSource = "ocr_pending"
		acceptReq.Fingerprint = acceptReq.LegacyOCRFingerprint
		if acceptReq.Fingerprint == "" {
			acceptReq.Fingerprint = chunker.ScopedFingerprint(req.Collection, string(fileData))
		}
	} else if pdfExtraction == nil {
		acceptReq.Fingerprint = uploadFingerprint(req.Collection, ft, text)
	}
	var accepted domain.AcceptOutcome // What became of the upload, for the file that the store keeps.
	switch {
	case pdfExtraction != nil:
		acceptReq.PDF = pdfExtraction
		acceptReq.TryLegacyPDFText = !acceptReq.CallerSupplied && opts.contentDedup == domain.ContentDedupCollection && pdfExtraction.Coverage == domain.PDFComplete
		if acceptMixedPDF(rw, r, wk, cs, opts, fileData, &acceptReq) {
			return
		}
	case keepsScan:
		acceptReq.Scan = opts.scans.question(upload.scanPages, fileData)
		if outcome, _ := acceptIngest(rw, r, wk, cs, acceptReq); outcome != domain.AcceptNeedsSource {
			return
		}
		done, keepErr := opts.scans.keep(r.Context(), &acceptReq, fileData)
		if keepErr != nil {
			writeScanNotKept(rw, r, keepErr)
			return
		}
		accepted = domain.AcceptConflict
		defer func() { done(accepted) }()
	case acceptReq.RequireSource && opts.contentDedup == domain.ContentDedupCollection:
		checkIdentity := acceptReq.CallerSupplied
		if !checkIdentity && s3Client != nil {
			_, matches, lookupErr := cs.CheckFingerprint(r.Context(), acceptReq.Fingerprint)
			if lookupErr != nil {
				writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
				return
			}
			checkIdentity = matches
		}
		if checkIdentity {
			outcome, _ := acceptIngest(rw, r, wk, cs, acceptReq)
			if outcome != domain.AcceptNeedsSource {
				return
			}
		}
	}
	if (ocrPending && !keepsScan || pdfExtraction != nil) && s3Client == nil {
		rw.Header().Set("Retry-After", "30")
		writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "storage", "source file storage is unavailable")
		return
	}
	var s3Key *string
	var written sourceWrite
	writer := sourceWriter{objects: s3Client, journal: opts.journal}
	if s3Client != nil {
		docType := formDocType
		if docType == "" {
			docType = domain.DefaultDocType
		}
		var uploadErr error
		written, uploadErr = writer.write(r.Context(), docID, req.Collection, docType, fileName, ft, "", fileData)
		if uploadErr != nil {
			slog.ErrorContext(r.Context(), "upload source file", "error", tracing.ErrorForTelemetry(r.Context(), uploadErr))
			rw.Header().Set("Retry-After", "30")
			writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "storage", "source file storage is unavailable")
			return
		}
		s3Key = &written.key
		acceptReq.Document.S3Key = s3Key
		acceptReq.SourceUpload = written.link
	}
	held := &heldResponse{ResponseWriter: rw}
	outcome, acceptErr := acceptIngest(held, r, wk, cs, acceptReq)
	accepted = outcome
	// Reconciliation owns every unadopted journaled upload. It fences acceptance
	// and checks the full version history, including writes the SDK retried.
	unused := s3Key != nil && written.link == nil && outcome != domain.AcceptAccepted
	held.send(r.Context(), unused)
	if unused {
		releaseAttemptObject(r.Context(), cs, s3Client, docID, *s3Key, acceptErr)
	}
}

// releaseAttemptObject removes the object a refused attempt wrote. Each attempt
// owns a distinct key, so this never touches another acceptance's file. When
// acceptance is uncertain, a stored key equal to the attempt's proves it
// committed, and an unreadable state keeps the object for reconciliation.
func releaseAttemptObject(ctx context.Context, cs domain.ChunkStore, s3Client ObjectStore, docID, key string, acceptErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if acceptErr != nil {
		storedKey, lookupErr := cs.GetDocumentS3Key(cleanupCtx, domain.DocumentID(docID))
		if lookupErr != nil || (storedKey != nil && *storedKey == key) {
			if tracing.RedactIdentifiers(cleanupCtx) {
				slog.WarnContext(cleanupCtx, "retain source file after uncertain acceptance", "error", tracing.ErrorForTelemetry(cleanupCtx, lookupErr))
			} else {
				slog.WarnContext(cleanupCtx, "retain source file after uncertain acceptance", "document_id", docID, "error", tracing.ErrorForTelemetry(cleanupCtx, lookupErr))
			}
			return
		}
	}
	if err := s3Client.Delete(cleanupCtx, key); err != nil {
		slog.ErrorContext(cleanupCtx, "remove unaccepted source file", "error", tracing.ErrorForTelemetry(cleanupCtx, err))
	}
}

func inspectPDFUpload(ctx context.Context, extract func(context.Context, []byte) (domain.PDFPages, error), data []byte, layoutMode bool) (*domain.PDFExtraction, string, error) {
	pages, err := extract(ctx, data)
	if err != nil {
		return nil, "", err
	}
	if validationErr := pages.Validate(); validationErr != nil {
		return nil, "", validationErr
	}
	if layoutMode {
		hasContent := false
		for _, page := range pages {
			if page.Evidence != domain.PDFBlank {
				hasContent = true
				break
			}
		}
		if !hasContent {
			return nil, "", extractor.ErrNoText
		}
		return &domain.PDFExtraction{Profile: domain.LayoutPDFProfile, Pages: pages, Coverage: domain.PDFPending}, "", nil
	}
	profile := &domain.PDFExtraction{Profile: domain.MixedPDFProfile, Pages: pages, Coverage: pages.CoverageBeforeOCR()}
	if profile.Coverage == domain.PDFPending {
		return profile, "", nil
	}
	text := pages.Text()
	if len(text) < domain.MinPDFTextBytes {
		return nil, "", extractor.ErrNoText
	}
	return profile, text, nil
}
