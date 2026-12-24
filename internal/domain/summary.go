package domain

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// DocumentSummary describes a document without its content. Its JSON form omits the metadata.
type DocumentSummary struct {
	ID                        string          `json:"document_id"`
	DocType                   string          `json:"doc_type"`
	Collection                string          `json:"collection"`
	S3Key                     *string         `json:"s3_key,omitempty"`
	Status                    string          `json:"status"`
	ChunkCount                int             `json:"chunk_count"`
	FileName                  *string         `json:"file_name"`
	FileType                  *string         `json:"file_type"`
	CreatedAt                 time.Time       `json:"created_at"`
	UpdatedAt                 time.Time       `json:"updated_at"`
	CompletedAt               *time.Time      `json:"completed_at"`
	LastError                 *string         `json:"last_error,omitempty"`
	Incarnation               string          `json:"-"`
	IndexVisibility           IndexVisibility `json:"index_visibility,omitempty"`
	IndexVisibilityObservedAt *time.Time      `json:"index_visibility_observed_at,omitempty"`
	PDFCoverage               PDFCoverage     `json:"pdf_coverage,omitempty"`
	// TableRows is the number of rows of a table, without the names of its columns.
	TableRows *int            `json:"table_rows,omitempty"`
	Metadata  json.RawMessage `json:"-"`
	// Extraction is nil unless the extraction projection read it.
	Extraction *DocumentExtraction `json:"extraction,omitempty"`
	// Ingestion is set by the lookup of one status for a document that is being processed. It has a limit of
	// attempts only after Bound, and the JSON form omits it without one.
	Ingestion *DocumentIngestion `json:"ingestion,omitempty"`
}

// DocumentExtraction tells which extraction rules produced a document's text and
// chunks. Version is nil until completion, and when a release without numbered
// rules took part. Outdated is true for a completed document whose Version is nil
// or below the current rules of its file type.
type DocumentExtraction struct {
	Version  *int `json:"version"`
	Outdated bool `json:"outdated"`
}

// DocumentIngestion tells how far the attempts to ingest a document have come. It holds no text of an error:
// the cause of a failed attempt stays in the log and, after the last attempt, in the last error of the document.
// Attempt counts the present or last attempt, and is 0 before the first. NextAttemptAt is the time from which the
// next attempt may start, and is nil while an attempt runs. A time in the past means that the attempt is due and no
// worker has taken it yet.
type DocumentIngestion struct {
	Attempt       int        `json:"attempt"`
	MaxAttempts   int        `json:"max_attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
}

// Bound sets the number of attempts after which the document fails, which is a setting of the service and not of the
// stored job. The job counts the claim that exceeds the limit and fails the document at once, so Attempt never
// passes the limit. It returns nil when the limit is unknown, because the object would then mislead. An object
// without a limit is never written as JSON, so a lookup that skips Bound shows none.
func (i *DocumentIngestion) Bound(maxAttempts int) *DocumentIngestion {
	if i == nil || maxAttempts < 1 {
		return nil
	}
	bounded := *i
	bounded.MaxAttempts = maxAttempts
	bounded.Attempt = min(bounded.Attempt, maxAttempts)
	return &bounded
}

type documentSummaryJSON DocumentSummary

func (d DocumentSummary) jsonFields() documentSummaryJSON {
	if d.Status != "failed" {
		d.LastError = nil
	}
	if d.Status != "processing" || d.Ingestion != nil && d.Ingestion.MaxAttempts < 1 {
		d.Ingestion = nil
	}
	return documentSummaryJSON(d)
}

// MarshalJSON exposes the last error only for failed documents.
func (d DocumentSummary) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.jsonFields())
}

// DocumentIncarnationSummary encodes an explicitly requested incarnation with the summary.
type DocumentIncarnationSummary struct {
	DocumentSummary
	Incarnation string `json:"incarnation"`
}

// WithIncarnation adds the selected incarnation to the summary's JSON projection.
func (d DocumentSummary) WithIncarnation() DocumentIncarnationSummary {
	return DocumentIncarnationSummary{DocumentSummary: d, Incarnation: d.Incarnation}
}

// MarshalJSON encodes the incarnation alongside the standard summary fields.
func (d DocumentIncarnationSummary) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		documentSummaryJSON
		Incarnation string `json:"incarnation"`
	}{d.jsonFields(), d.Incarnation})
}

// DocumentMetadataSummary encodes explicitly requested metadata with the summary.
type DocumentMetadataSummary struct {
	DocumentSummary
	Incarnation string          `json:"incarnation,omitempty"`
	Metadata    json.RawMessage `json:"metadata"`
}

// WithMetadata adds the selected metadata to the summary's JSON projection, and
// the incarnation when includeIncarnation is set.
func (d DocumentSummary) WithMetadata(includeIncarnation bool) DocumentMetadataSummary {
	summary := DocumentMetadataSummary{DocumentSummary: d, Metadata: d.Metadata}
	if len(summary.Metadata) == 0 {
		summary.Metadata = json.RawMessage(`{}`)
	}
	if includeIncarnation {
		summary.Incarnation = d.Incarnation
	}
	return summary
}

// MarshalJSON encodes the metadata alongside the standard summary fields.
func (d DocumentMetadataSummary) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		documentSummaryJSON
		Incarnation string          `json:"incarnation,omitempty"`
		Metadata    json.RawMessage `json:"metadata"`
	}{d.jsonFields(), d.Incarnation, d.Metadata})
}

// DocumentLister supports ordered document inventory and status lookups.
type DocumentLister interface {
	StreamDocuments(context.Context, func(DocumentSummary) error) error
	ListDocumentsPage(ctx context.Context, after string, limit int) ([]DocumentSummary, error)
	GetDocumentSummary(ctx context.Context, id DocumentID) (*DocumentSummary, error)
}

// DocumentIncarnationLister provides a summary projection that reads document incarnations.
type DocumentIncarnationLister interface {
	WithDocumentIncarnations() DocumentLister
}

// DocumentMetadataLister provides a summary projection that reads stored metadata.
// It keeps an incarnation projection that is already selected. A page can hold
// fewer documents than the limit without being the last one.
type DocumentMetadataLister interface {
	WithDocumentMetadata() DocumentLister
}

var (
	// ErrDocumentDeletionOpen indicates that an unfinished deletion can still remove the document.
	ErrDocumentDeletionOpen = errors.New("document has an open deletion")
	// ErrDocumentBusy indicates that another operation held the document for longer than a change waits.
	ErrDocumentBusy = errors.New("document is in use by another operation")
)

// DocumentMetadataChange names the top-level metadata fields to write and to remove. A field is written as a
// whole. Fields that are not named stay as they are, so two changes to different fields never lose each other.
type DocumentMetadataChange struct {
	// Incarnation is the lifetime that the caller observed. Empty accepts any.
	Incarnation string
	Set         map[string]any
	Remove      []string
	// Accept can refuse the metadata that the change results in. Its error is returned, and nothing is written.
	Accept func(metadata map[string]any) error
}

// ChangedDocumentMetadata is the stored metadata after a change. Written is false when the document already had
// every value.
type ChangedDocumentMetadata struct {
	Incarnation string
	Metadata    json.RawMessage
	Written     bool
}

// DocumentMetadataChanger changes the metadata of a stored document. An absent document, or one whose
// checkpointed deletion has begun, returns ErrDocumentNotFound, and another incarnation
// ErrDeletionPreconditionFailed.
type DocumentMetadataChanger interface {
	ChangeDocumentMetadata(ctx context.Context, id DocumentID, change DocumentMetadataChange) (ChangedDocumentMetadata, error)
}

// DocumentSearch selects completed documents by their stored metadata. Empty labels select every collection or type.
type DocumentSearch struct {
	Collection string
	DocType    string
	Conditions []MetadataCondition
	// After is the document ID that the page follows. Empty starts with the first document.
	After string
	// Limit is the largest number of documents of the page. Zero only counts.
	Limit           int
	IncludeMetadata bool
}

// FoundDocuments is one page of a document search, in ascending ID order, with the numbers of the whole search. All of
// it describes one state of the store.
type FoundDocuments struct {
	Documents []DocumentSummary
	// More reports whether matching documents follow the page. It is false for a search that only counts.
	More bool
	// Total counts the completed documents that satisfy every condition, on every page.
	Total int
	// NotCompleted counts the documents that satisfy every condition while they are processed, or after they failed.
	NotCompleted int
	// Missing has one entry for each key of the conditions, in their order.
	Missing []MissingMetadata
}

// MissingMetadata counts the completed documents of the collection and type of a search that a condition on Key can
// never select, whatever its value is: they have no such field, or no value of a type that the condition compares.
type MissingMetadata struct {
	Key       string `json:"key"`
	Documents int    `json:"documents"`
}

// DocumentFinder finds and counts documents by their stored metadata.
type DocumentFinder interface {
	FindDocuments(ctx context.Context, search DocumentSearch) (FoundDocuments, error)
}

// DocumentExtractionLister provides a summary projection that reads the version of
// the extraction rules. It keeps the projections that are already selected.
type DocumentExtractionLister interface {
	WithDocumentExtraction() DocumentLister
}

// CollectionDocumentLister applies a collection predicate before ordering and pagination.
type CollectionDocumentLister interface {
	StreamDocumentsInCollection(ctx context.Context, collection string, visit func(DocumentSummary) error) error
	ListDocumentsPageInCollection(ctx context.Context, after string, limit int, collection string) ([]DocumentSummary, error)
}

// ScopedPolicyState captures the principal's activity and inventory revision
// together with the catalog revision used for audit provenance.
type ScopedPolicyState struct {
	Active          bool
	Revision        int64
	CatalogRevision int64
}

// ScopedDocumentPage contains one page of summaries visible to a verified principal.
type ScopedDocumentPage struct {
	Active          bool
	Revision        int64
	CatalogRevision int64
	Documents       []DocumentSummary
}

// ScopedDocumentSummary contains one summary visible to a verified principal.
type ScopedDocumentSummary struct {
	Active          bool
	Revision        int64
	CatalogRevision int64
	Document        *DocumentSummary
}

// ScopedDocumentLister enforces tenant and read grants inside inventory and status lookups.
type ScopedDocumentLister interface {
	ScopedPolicyState(ctx context.Context, principal Principal) (ScopedPolicyState, error)
	ListScopedDocumentsPage(ctx context.Context, principal Principal, after string, limit int, collection string, includeIncarnation bool) (ScopedDocumentPage, error)
	GetScopedDocumentSummary(ctx context.Context, principal Principal, id DocumentID, includeIncarnation bool) (ScopedDocumentSummary, error)
}

// ScopedExtractionLister provides scoped summaries that also read the version of
// the extraction rules, for the same documents.
type ScopedExtractionLister interface {
	WithScopedExtraction() ScopedDocumentLister
}
