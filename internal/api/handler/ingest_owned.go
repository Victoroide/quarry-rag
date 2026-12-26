package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
)

const multipartMemoryBytes = 32 << 20

// ownedIngestHandler admits uploads for a verified principal. Every step that
// can read, write or reveal shared state runs only after the principal's create
// permission and the supplied identity are authorized, and it uses only
// private identity. A deployment that cannot guarantee that refuses all uploads.
func ownedIngestHandler(wk *worker.Worker, cs domain.ChunkStore, s3Client ObjectStore, maxUploadBytes int64, opts ingestOptions) http.HandlerFunc {
	store, capable := cs.(domain.OwnedIngestStore)
	if !capable || opts.contentDedup != domain.ContentDedupOff {
		slog.Error("owned ingestion requires private content identity and an owner-aware store")
		return func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Cache-Control", "private, no-store")
			writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
		}
	}
	return func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "private, no-store")
		subject, ok := middleware.SubjectFromContext(r.Context())
		if !ok || !subject.ValidAt(time.Now()) {
			var auditSubject *middleware.VerifiedSubject
			if ok {
				auditSubject = &subject
			}
			recordSecurityAuditBestEffort(r.Context(), opts.audit, auditSubject, nil, "ingest", "deny", "credential_expired", "", "")
			writeJSONError(r.Context(), rw, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
			return
		}
		if len(r.Header.Values(evaluation.ReceiptHeader)) != 0 {
			recordSecurityAuditBestEffort(r.Context(), opts.audit, &subject, nil, "ingest", "deny", "evaluation_fixtures_disabled", "", "")
			fixtureUnavailable(r.Context(), rw)
			return
		}
		ingest := ownedIngest{store: store, cs: cs, wk: wk, s3: s3Client, maxUpload: maxUploadBytes, opts: opts, principal: subject.Principal, validUntil: subject.ExpiresAt, recheckTrust: subject.RecheckTrust}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err == nil && mediaType == "multipart/form-data" {
			ingest.file(rw, r)
			return
		}
		ingest.json(rw, r)
	}
}

type ownedIngest struct {
	store      domain.OwnedIngestStore
	cs         domain.ChunkStore
	wk         *worker.Worker
	s3         ObjectStore
	maxUpload  int64
	opts       ingestOptions
	principal  domain.Principal
	validUntil time.Time
	// recheckTrust confirms the signing key is still trusted. It may be nil.
	recheckTrust func() error
}

func (o ownedIngest) auditSubject() *middleware.VerifiedSubject {
	return &middleware.VerifiedSubject{Principal: o.principal, ExpiresAt: o.validUntil, RecheckTrust: o.recheckTrust}
}

// trusted reports whether the signing key is still trusted. Otherwise it records
// the refusal and writes the answer.
func (o ownedIngest) trusted(rw http.ResponseWriter, r *http.Request, docID string) bool {
	subject := o.auditSubject()
	refusal := checkTrust(*subject, time.Now)
	if refusal == nil {
		return true
	}
	refusal.refuse(r.Context(), rw, o.opts.audit, subject, "ingest", docID, "")
	return false
}

// acceptAudit maps a durable acceptance decision to the audit pair of the
// ingest event. record is false when the acceptance transaction already
// recorded the allow event. Every declared outcome has an explicit pair, and
// known is false only for an outcome this mapping has never seen.
func acceptAudit(outcome domain.AcceptOutcome) (auditOutcome, reason string, record, known bool) {
	switch outcome {
	case domain.AcceptAccepted, domain.AcceptDuplicate, domain.AcceptInProgress, domain.AcceptRequeued:
		return "", "", false, true
	case domain.AcceptConflict, domain.AcceptDeletionConflict:
		return "deny", "conflict", true, true
	case domain.AcceptNotFound:
		return "deny", "not_found", true, true
	case domain.AcceptForbidden:
		return "deny", "access_denied", true, true
	case domain.AcceptUnauthorized:
		return "deny", "credential_expired", true, true
	case domain.AcceptNeedsSource, domain.AcceptOCRRetryRequired, domain.AcceptNeedsPDFText,
		domain.AcceptOCRRetryAfterExpiry, domain.AcceptUploadExpired, domain.AcceptOCRUnavailable:
		return "deny", "precondition_failed", true, true
	case domain.AcceptQueueFull:
		return "error", "queue_full", true, true
	case domain.AcceptFrozen:
		return "error", "writers_frozen", true, true
	}
	return "error", "accept_failed", true, false
}

func (o ownedIngest) recordAcceptFailure(ctx context.Context, outcome domain.AcceptOutcome, err error, docID string) {
	auditOutcome, reason := "error", "accept_failed"
	if err == nil {
		var record bool
		if auditOutcome, reason, record, _ = acceptAudit(outcome); !record {
			return
		}
	}
	recordSecurityAuditBestEffort(ctx, o.opts.audit, o.auditSubject(), nil, "ingest", auditOutcome, reason, docID, "")
}

// expired answers and records a failed step when the credential has ended the
// request. The request context decides, because a step can report an error of its
// own, as the extractor does for every time limit.
func (o ownedIngest) expired(rw http.ResponseWriter, r *http.Request, docID string) bool {
	if !errors.Is(credentialFailure(r.Context().Err(), *o.auditSubject(), time.Now()), pipeline.ErrCredentialExpired) {
		return false
	}
	recordSecurityAuditBestEffort(r.Context(), o.opts.audit, o.auditSubject(), nil, "ingest", "deny", "credential_expired", docID, "")
	writeJSONError(r.Context(), rw, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
	return true
}

// authorize decides, before any extraction or external write, whether the
// principal may use the supplied identity. An identity the principal cannot use
// receives one answer whatever the reason. The trust check comes last.
func (o ownedIngest) authorize(rw http.ResponseWriter, r *http.Request, collection, supplied string) (domain.OwnedTarget, *domain.OwnerBinding, bool) {
	target, err := o.store.AuthorizeOwnedIngest(r.Context(), o.principal, collection, domain.DocumentID(supplied))
	if err != nil {
		if o.expired(rw, r, supplied) {
			return target, nil, false
		}
		slog.ErrorContext(r.Context(), "authorize owned ingest", "error", tracing.ErrorForTelemetry(r.Context(), err))
		recordSecurityAuditBestEffort(r.Context(), o.opts.audit, o.auditSubject(), nil, "ingest", "error", "authorize_failed", supplied, "")
		writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
		return target, nil, false
	}
	switch {
	case target.Decision == domain.OwnedForbidden:
		recordSecurityAuditBestEffort(r.Context(), o.opts.audit, o.auditSubject(), nil, "ingest", "deny", "access_denied", supplied, "")
		writeJSONError(r.Context(), rw, http.StatusForbidden, "forbidden", "access denied")
		return target, nil, false
	case target.Decision == domain.OwnedNotFound, target.Decision == domain.OwnedNew && supplied != "",
		target.Decision != domain.OwnedNew && (supplied == "" || target.Incarnation == ""):
		recordSecurityAuditBestEffort(r.Context(), o.opts.audit, o.auditSubject(), nil, "ingest", "deny", "not_found", supplied, "")
		writeJSONError(r.Context(), rw, http.StatusNotFound, "not_found", "document not found")
		return target, nil, false
	}
	if !o.trusted(rw, r, supplied) {
		return target, nil, false
	}
	incarnation := target.Incarnation
	if target.Decision == domain.OwnedNew {
		incarnation = uuid.NewString()
	}
	return target, &domain.OwnerBinding{Principal: o.principal, Incarnation: incarnation, ValidUntil: o.validUntil}, true
}

func (o ownedIngest) request(docID string, supplied bool, collection, docType string, owner *domain.OwnerBinding) domain.AcceptRequest {
	return domain.AcceptRequest{
		Document:       domain.Document{ID: domain.DocumentID(docID)},
		CallerSupplied: supplied,
		DocType:        docType,
		Collection:     collection,
		ContentDedup:   domain.ContentDedupOff,
		MaxPending:     o.opts.maxPending,
		Owner:          owner,
		// Hosted vectors written for an owned document carry its revision whenever the database allows it.
		SupportsScopedVectors: true,
	}
}

func (o ownedIngest) json(rw http.ResponseWriter, r *http.Request) {
	if !isJSONRequest(r) {
		writeJSONError(r.Context(), rw, http.StatusUnsupportedMediaType, "validation", "Content-Type must be application/json or multipart/form-data")
		return
	}
	var req IngestRequest
	release, ok := decodeIngest(rw, r, &req, func() bool { return o.expired(rw, r, "") })
	if !ok {
		return
	}
	defer release()
	req.Content = strings.ReplaceAll(req.Content, "\x00", "")
	apiErr := validateIngestRequest(&req)
	if apiErr == nil {
		apiErr = validateOwnedMetadata(req.Metadata)
	}
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	docID, ok := ingestDocumentID(r.Context(), rw, req.DocumentID)
	if !ok {
		return
	}
	_, owner, ok := o.authorize(rw, r, req.Collection, suppliedID(req.DocumentID, docID))
	if !ok {
		return
	}
	acceptReq := o.request(docID, req.DocumentID != "", req.Collection, req.DocType, owner)
	acceptReq.Document.Content = req.Content
	acceptReq.Document.Metadata = req.Metadata
	acceptReq.Fingerprint = chunker.ScopedFingerprint(req.Collection, req.Content)
	outcome, acceptErr := acceptIngest(rw, r, o.wk, o.cs, acceptReq)
	ownedOutcomeUnresolved(rw, r, outcome)
	o.recordAcceptFailure(r.Context(), outcome, acceptErr, docID)
}

// formField returns the only value of a multipart field. Query parameters never
// supply a field, and a repeated field is rejected rather than resolved by order.
func formField(form *multipart.Form, name string) (value string, present bool, apiErr *APIError) {
	values, present := form.Value[name]
	if !present {
		return "", false, nil
	}
	if len(values) != 1 {
		return "", true, &APIError{Error: "validation", Message: name + " must be supplied at most once"}
	}
	return values[0], true, nil
}

// uploadFieldNames are the multipart fields of an upload, in the order a refusal
// reports them. A query parameter with one of these names is refused rather than
// ignored, so a caller who meant a form field learns that it had no effect.
var uploadFieldNames = [...]string{"document_id", "doc_type", "collection", "metadata", "encoding"}

// uploadQueryRefusal explains why a multipart upload's query string is refused:
// it cannot be parsed, or it names an upload field, even with an empty value. It
// returns the empty string for an acceptable query. The multipart parser reads
// the query as well, and no field is ever taken from it.
func uploadQueryRefusal(rawQuery string) string {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "invalid query parameters"
	}
	for _, name := range uploadFieldNames {
		if values.Has(name) {
			return name + " must be sent as a form field"
		}
	}
	return ""
}

// uploadQueryValid writes the 400 for a refused query string, before the upload
// takes a slot or its body is read, and reports whether the request may go on.
func uploadQueryValid(rw http.ResponseWriter, r *http.Request) bool {
	if message := uploadQueryRefusal(r.URL.RawQuery); message != "" {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", message)
		return false
	}
	return true
}

type ownedFields struct {
	suppliedID string
	collection string
	docType    string
	metadata   map[string]any
	encoding   string
}

// suppliedID is the canonical form of an identity the caller chose, or empty.
func suppliedID(raw, canonical string) string {
	if raw == "" {
		return ""
	}
	return canonical
}

// parseOwnedFields reads every field before any decision. The whole body has been
// parsed under the upload limit, so field order cannot change what is enforced.
func parseOwnedFields(form *multipart.Form, fileName string) (ownedFields, *APIError) {
	fields := ownedFields{metadata: make(map[string]any)}
	for _, field := range []struct {
		name string
		dest *string
	}{{"document_id", &fields.suppliedID}, {"doc_type", &fields.docType}, {"collection", &fields.collection}} {
		value, _, apiErr := formField(form, field.name)
		if apiErr != nil {
			return fields, apiErr
		}
		*field.dest = value
	}
	encoding, apiErr := uploadEncoding(form)
	if apiErr != nil {
		return fields, apiErr
	}
	fields.encoding = encoding
	raw, present, apiErr := formField(form, "metadata")
	if apiErr != nil {
		return fields, apiErr
	}
	if present {
		fields.metadata, apiErr = decodeFormMetadata(raw)
		if apiErr != nil {
			return fields, apiErr
		}
		if reservedErr := validateOwnedMetadata(fields.metadata); reservedErr != nil {
			return fields, reservedErr
		}
	}
	fields.metadata["source_file"] = fileName
	req := IngestRequest{DocType: fields.docType, Collection: fields.collection, Metadata: fields.metadata}
	if fieldErr := validateIngestFields(&req); fieldErr != nil {
		return fields, fieldErr
	}
	fields.docType, fields.collection = req.DocType, req.Collection
	return fields, nil
}

func (o ownedIngest) file(rw http.ResponseWriter, r *http.Request) {
	if !uploadQueryValid(rw, r) {
		return
	}
	if o.opts.limiter != nil {
		release, err := o.opts.limiter.AcquireFor(r.Context(), o.principal)
		if err != nil {
			if o.expired(rw, r, "") {
				return
			}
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
	header, ok := readUploadFile(rw, r, o.maxUpload)
	if !ok {
		return
	}
	fields, apiErr := parseOwnedFields(r.MultipartForm, header.Filename)
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	docID, ok := ingestDocumentID(r.Context(), rw, fields.suppliedID)
	if !ok {
		return
	}
	target, owner, ok := o.authorize(rw, r, fields.collection, suppliedID(fields.suppliedID, docID))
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
	fileData, err := io.ReadAll(file)
	if err != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "failed to read file")
		return
	}
	ft, extractCtx, err := resolveUploadType(r.Context(), header.Filename, fileData, fields.encoding, o.opts.ocr)
	if err != nil {
		if o.expired(rw, r, docID) {
			return
		}
		writeExtractionError(rw, r, err)
		return
	}
	upload, apiErr, extractErr := extractUploadText(extractCtx, o.opts, ft, fileData)
	if extractErr != nil {
		if o.expired(rw, r, docID) {
			return
		}
		writeExtractionError(rw, r, extractErr)
		return
	}
	if apiErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, apiErr.Error, apiErr.Message)
		return
	}
	ftStr, fileName := string(ft), header.Filename
	acceptReq := o.request(docID, fields.suppliedID != "", fields.collection, fields.docType, owner)
	acceptReq.Document.Metadata = fields.metadata
	acceptReq.Document.FileName, acceptReq.Document.FileType, acceptReq.Document.TextSource = &fileName, &ftStr, "parser"
	acceptReq.Document.Content, acceptReq.Hidden, acceptReq.Attachments = upload.text, upload.hidden, upload.attachments
	keepsScan := upload.ocrPending && o.opts.scans != nil
	acceptReq.RequireSource = o.s3 != nil || upload.ocrPending && !keepsScan || upload.pdf != nil
	switch {
	case upload.pdf != nil:
		setPDFOriginalFingerprints(&acceptReq, fileData, activePDFProfile(o.opts))
		acceptReq.PDF = upload.pdf
	case upload.ocrPending:
		acceptReq.Document.TextSource = "ocr_pending"
		acceptReq.Fingerprint = chunker.ScopedFingerprint(fields.collection, string(fileData))
	default:
		acceptReq.Fingerprint = uploadFingerprint(fields.collection, ft, upload.text)
	}
	if keepsScan {
		acceptReq.Scan = o.opts.scans.question(upload.scanPages, fileData)
	}
	if target.Decision == domain.OwnedExisting {
		o.acceptExisting(rw, r, fileData, acceptReq)
		return
	}
	var accepted domain.AcceptOutcome // What became of the upload, for the file that the store keeps.
	if keepsScan {
		done, ok := o.askAndKeep(rw, r, &acceptReq, fileData)
		if !ok {
			return
		}
		accepted = domain.AcceptConflict
		defer func() { done(accepted) }()
	}
	if (upload.ocrPending && !keepsScan || upload.pdf != nil) && o.s3 == nil {
		recordSecurityAuditBestEffort(r.Context(), o.opts.audit, o.auditSubject(), nil, "ingest", "error", "storage_unavailable", docID, owner.Incarnation)
		rw.Header().Set("Retry-After", "30")
		writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "storage", "source file storage is unavailable")
		return
	}
	var written sourceWrite
	if o.s3 != nil {
		docType := fields.docType
		if docType == "" {
			docType = domain.DefaultDocType
		}
		writer := sourceWriter{objects: o.s3, journal: o.opts.journal}
		var uploadErr error
		written, uploadErr = writer.write(r.Context(), docID, fields.collection, docType, fileName, ft, owner.Incarnation, fileData)
		if uploadErr != nil {
			if o.expired(rw, r, docID) {
				return
			}
			slog.ErrorContext(r.Context(), "upload source file", "error", tracing.ErrorForTelemetry(r.Context(), uploadErr))
			recordSecurityAuditBestEffort(r.Context(), o.opts.audit, o.auditSubject(), nil, "ingest", "error", "storage_unavailable", docID, owner.Incarnation)
			rw.Header().Set("Retry-After", "30")
			writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "storage", "source file storage is unavailable")
			return
		}
		acceptReq.Document.S3Key = &written.key
		acceptReq.SourceUpload = written.link
	}
	held := &heldResponse{ResponseWriter: rw}
	outcome, acceptErr := domain.AcceptUnauthorized, error(nil)
	if o.trusted(held, r, docID) {
		outcome, acceptErr = acceptIngest(held, r, o.wk, o.cs, acceptReq)
		accepted = outcome
		ownedOutcomeUnresolved(held, r, outcome)
		o.recordAcceptFailure(r.Context(), outcome, acceptErr, docID)
	}
	unused := acceptReq.Document.S3Key != nil && written.link == nil && outcome != domain.AcceptAccepted
	held.send(r.Context(), unused)
	if unused {
		releaseAttemptObject(r.Context(), o.cs, o.s3, docID, written.key, acceptErr)
	}
}

// acceptExisting retries the caller's document without writing an object. The
// store can request the legacy parser fingerprint after confirming ownership
// and create permission. The second acceptance checks both again. Extraction
// precedes each acceptance, so the trust check is repeated for each.
func (o ownedIngest) acceptExisting(rw http.ResponseWriter, r *http.Request, file []byte, req domain.AcceptRequest) {
	if req.Scan != nil {
		done, needed := o.askAndKeep(rw, r, &req, file)
		if !needed {
			return
		}
		outcome := domain.AcceptConflict
		defer func() { done(outcome) }()
		if !o.trusted(rw, r, string(req.Document.ID)) {
			return
		}
		var acceptErr error
		outcome, acceptErr = acceptIngest(rw, r, o.wk, o.cs, req)
		ownedOutcomeUnresolved(rw, r, outcome)
		o.recordAcceptFailure(r.Context(), outcome, acceptErr, string(req.Document.ID))
		return
	}
	if !o.trusted(rw, r, string(req.Document.ID)) {
		return
	}
	outcome, acceptErr := acceptIngest(rw, r, o.wk, o.cs, req)
	if outcome == domain.AcceptNeedsPDFText && req.PDF != nil {
		text, err := o.opts.extract(r.Context(), extractor.FileTypePDF, file)
		switch {
		case err != nil && o.expired(rw, r, string(req.Document.ID)):
			return
		case err != nil && extractionErrorIs(err, extractor.ErrNoText):
			o.recordAcceptFailure(r.Context(), domain.AcceptConflict, nil, string(req.Document.ID))
			writeJSONError(r.Context(), rw, http.StatusConflict, "conflict", "document_id already exists with different content")
			return
		case err != nil:
			writeExtractionError(rw, r, err)
			return
		}
		req.LegacyParserFingerprint = chunker.ScopedFingerprint(req.Collection, strings.ReplaceAll(text, "\x00", ""))
		if !o.trusted(rw, r, string(req.Document.ID)) {
			return
		}
		outcome, acceptErr = acceptIngest(rw, r, o.wk, o.cs, req)
	}
	ownedOutcomeUnresolved(rw, r, outcome)
	o.recordAcceptFailure(r.Context(), outcome, acceptErr, string(req.Document.ID))
}

// askAndKeep asks the store about a scan and keeps its file when the store needs it. Otherwise it has answered the request
// and reports false.
func (o ownedIngest) askAndKeep(rw http.ResponseWriter, r *http.Request, req *domain.AcceptRequest, file []byte) (done func(domain.AcceptOutcome), needed bool) {
	id := string(req.Document.ID)
	if !o.trusted(rw, r, id) {
		return nil, false
	}
	outcome, acceptErr := acceptIngest(rw, r, o.wk, o.cs, *req)
	if outcome != domain.AcceptNeedsSource || acceptErr != nil {
		o.recordAcceptFailure(r.Context(), outcome, acceptErr, id)
		return nil, false
	}
	done, err := o.opts.scans.keep(r.Context(), req, file)
	if err != nil {
		if !o.expired(rw, r, id) {
			o.recordAcceptFailure(r.Context(), outcome, err, id)
			writeScanNotKept(rw, r, err)
		}
		return nil, false
	}
	return done, true
}

func ownedOutcomeUnresolved(rw http.ResponseWriter, r *http.Request, outcome domain.AcceptOutcome) {
	if outcome == domain.AcceptNeedsSource || outcome == domain.AcceptNeedsPDFText {
		slog.ErrorContext(r.Context(), "owned acceptance left an unresolved outcome", "outcome", outcome)
		writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
	}
}
