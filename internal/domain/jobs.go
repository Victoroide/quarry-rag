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
	LegacyParserFingerprint  string
	LegacyOCRFingerprint     string
	TryLegacyPDFText         bool
	// OCRUnavailable refuses to queue a stored PDF for text detection.
	OCRUnavailable bool
	// SupportsScopedVectors permits tagged admission if the database is active.
	SupportsScopedVectors bool
	// SourceUpload, when set, must still be staged for the new document's original file.
	SourceUpload *SourceUploadLink
	// Owner binds the document to a verified principal. Owned acceptance never
	// reads or writes shared content fingerprints.
	Owner *OwnerBinding
}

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
}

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
