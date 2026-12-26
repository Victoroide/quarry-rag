package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// AcceptOutcome describes the atomic acceptance decision.
type AcceptOutcome int

// Acceptance outcomes distinguish existing documents from newly queued work.
const (
	AcceptAccepted AcceptOutcome = iota
	AcceptDuplicate
	AcceptInProgress
	AcceptRequeued
	AcceptConflict
	AcceptQueueFull
	AcceptNeedsSource
	AcceptOCRRetryRequired
	AcceptNeedsPDFText
	AcceptOCRRetryAfterExpiry
	AcceptUploadExpired
	// AcceptOCRUnavailable reports a stored PDF that needs text detection, which this server does not have.
	AcceptOCRUnavailable
	// AcceptDeletionConflict reports a document identity reserved by an unfinished or held deletion.
	AcceptDeletionConflict
	// AcceptNotFound reports a supplied identity that the caller cannot use.
	// Missing, unreserved, deleted, unassigned and foreign identities are the same outcome.
	AcceptNotFound
	// AcceptForbidden reports a principal without current permission to create in the collection.
	AcceptForbidden
	// AcceptUnauthorized reports a subject credential that expired before durable acceptance.
	AcceptUnauthorized
	AcceptFrozen
)

// ContentDedup controls whether uploads participate in collection-wide content matching.
type ContentDedup string

// Content deduplication policies distinguish shared and document-bound identity.
const (
	ContentDedupCollection ContentDedup = "collection"
	ContentDedupOff        ContentDedup = "off"
)

// AcceptRequest supplies document identity, content, and queue admission limits.
type AcceptRequest struct {
	Document                 Document
	CallerSupplied           bool
	Fingerprint              string
	DocType                  string
	Collection               string
	ContentDedup             ContentDedup
	RequireSource            bool
	MaxPending               int
	EvaluationReceipt        string
	EvaluationVectorIdentity string
	PDFProfile               string
	PDF                      *PDFExtraction
	Hidden                   *HiddenParts // Of a workbook, for the answer to the upload. It is not stored.
	Attachments              []Attachment // Of a message, for the same answer. They are not stored either.
	LegacyParserFingerprint  string
	LegacyOCRFingerprint     string
	TryLegacyPDFText         bool
	// OCRUnavailable refuses to queue a stored PDF for text detection.
	OCRUnavailable bool
	// Scan, when set, is the file of a document that waits for text detection, for a store that keeps such files.
	Scan *WaitingScan
	// SupportsScopedVectors permits tagged admission if the database is active.
	SupportsScopedVectors bool
	// SourceUpload, when set, must still be staged for the new document's original file.
	SourceUpload *SourceUploadLink
	// Owner binds the document to a verified principal. Owned acceptance never
	// reads or writes shared content fingerprints.
	Owner *OwnerBinding
}

// WaitingScan is the file of a document whose text is not detected yet, for a store that keeps such files.
type WaitingScan struct {
	// ID is the key under which the file was stored. It is empty in a request that asks first: the outcome is then
	// AcceptNeedsSource if the store needs the file and has room for it.
	ID     string
	Size   int64
	Pages  int
	Limits ScanLimits
}

// ScanLimits bounds the files of scans that a store keeps.
type ScanLimits struct {
	// Files is the number of files that wait, and Bytes the size of those and of the ones removed in the last hour.
	Files int
	Bytes int64
}

// NewScanLimits returns the limits for a queue of the given length: a quarter of its documents can be waiting scans.
func NewScanLimits(queue int, size int64) ScanLimits {
	return ScanLimits{Files: max(1, queue/4), Bytes: size}
}

// Tenant returns the part of the limits that one tenant can use.
func (l ScanLimits) Tenant() ScanLimits {
	return ScanLimits{Files: max(1, l.Files/2), Bytes: l.Bytes / 2}
}

// ScanKeeper stores the file of a scan before its document is accepted.
type ScanKeeper interface {
	// KeepScan returns the key of the stored file. The tenant is empty without delegated identities.
	KeepScan(ctx context.Context, tenant string, pages int, file []byte) (string, error)
	// DropScan removes a file that no document took.
	DropScan(ctx context.Context, id string) error
}

// ErrScanMissing reports a document whose file no longer waits for text detection.
var ErrScanMissing = errors.New("ocr: the stored file is missing, upload it again")

// AcceptResult identifies the document selected by acceptance.
type AcceptResult struct {
	DocumentID  DocumentID
	Outcome     AcceptOutcome
	Incarnation string
}

// DocumentAcceptor durably stores accepted documents and their pending work.
type DocumentAcceptor interface {
	AcceptDocument(context.Context, AcceptRequest) (AcceptResult, error)
}

// ExistingPDFAcceptor resolves an existing PDF without admitting a new document.
// Anonymous requests may match only collection-wide original-byte identities.
type ExistingPDFAcceptor interface {
	AcceptExistingPDF(ctx context.Context, request AcceptRequest, includeLegacy bool) (AcceptResult, error)
}

// Job carries the document and the current lease identity.
type Job struct {
	Document    Document
	DocType     string
	Attempts    int
	LeaseOwner  string
	LeaseToken  string
	Incarnation string
	// Tenant is the owner's tenant for documents assigned in the grant catalog.
	Tenant     string
	RevisionID string
	// Age is the time since the document was accepted, and LastWait the wait before this attempt, both at the claim.
	Age, LastWait time.Duration

	Collection    string
	PDF           *PDFExtraction
	ScopedVectors bool
}

// ClaimScope names the documents that a claim may take while a server is away.
type ClaimScope struct {
	// Text allows documents whose text is ready, and Detection those that still need text detection.
	Text, Detection bool
	// MinAge allows every document that was accepted at least this long ago.
	MinAge time.Duration
	// Kind leaves out the documents of the other kind, whatever their age.
	Kind ClaimKind
}

// ClaimKind is the next step of the documents that a claim takes.
type ClaimKind int

// A claim takes documents of both kinds, only scans that need text detection, or only documents with text.
const (
	ClaimAll ClaimKind = iota
	ClaimScans
	ClaimTexts
)

// JobStore coordinates durable ingestion through owned leases.
type JobStore interface {
	ClaimJob(context.Context, string, time.Duration, int) (*Job, error)
	HeartbeatJob(context.Context, Job, time.Duration) (bool, error)
	CompleteJob(context.Context, Job, []Chunk, IndexObservation) (bool, error)
	RetryJob(context.Context, Job, time.Duration, string) error
	// PostponeJob is RetryJob for an attempt that does not count.
	PostponeJob(context.Context, Job, time.Duration, string) error
	FailJob(context.Context, Job, string) error
	ReleaseJob(context.Context, Job) error
}

// JobVectorGuard claims provider mutations for a live job attempt.
type JobVectorGuard interface {
	MutateJobVectors(context.Context, Job, func(context.Context) error) error
}

// ErrPermanent marks failures that cannot succeed on retry.
var ErrPermanent = errors.New("permanent ingestion failure")

// Permanent preserves the original error while marking it non-retryable.
func Permanent(err error) error { return fmt.Errorf("%w: %w", ErrPermanent, err) }

// ErrVectorTargetUnresolved refuses a publication that a request without a known result could still change.
var ErrVectorTargetUnresolved = errors.New("vector mutation is unresolved for the publication target")

// ErrJobNotOwned indicates that a lease transition did not apply.
var ErrJobNotOwned = errors.New("ingestion job lease is not owned")
