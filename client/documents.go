package client

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ListOptions selects a document page. A zero limit uses 100 documents.
type ListOptions struct {
	Limit int
	After string

	Collection             string
	IncludeIndexVisibility bool
	// IncludePDFCoverage requests recorded mixed PDF extraction coverage.
	IncludePDFCoverage bool
	// IncludeMetadata requests stored caller metadata. A Limit above 100 is
	// refused with a 400 *APIError. A page ends once its metadata reaches 8 MiB,
	// so it can hold fewer documents than Limit; follow NextAfter until it is nil.
	IncludeMetadata bool
	// IncludeExtraction requests the version of the extraction rules.
	IncludeExtraction bool
}

// DocumentExtraction tells which extraction rules produced a document's text and
// chunks. Version is nil until completion, and for a document that a release
// without numbered rules processed. Outdated is true for a completed document
// whose Version is nil or below the current rules of its file type.
type DocumentExtraction struct {
	Version  *int `json:"version"`
	Outdated bool `json:"outdated"`
}

// DocumentIngestion tells how far the attempts to ingest a document that is being processed have come.
// It holds no text of an error. Attempt is the number of the present or last attempt, and 0 before the first.
// MaxAttempts is the number of attempts after which the document fails. NextAttemptAt is the time from
// which the next attempt may start, and is nil while an attempt runs; a time in the past means that no
// worker has taken the attempt yet.
type DocumentIngestion struct {
	Attempt       int        `json:"attempt"`
	MaxAttempts   int        `json:"max_attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
}

// DocumentSummary describes a document and its collection without its content.
type DocumentSummary struct {
	ID                        string     `json:"document_id"`
	DocType                   string     `json:"doc_type"`
	Collection                string     `json:"collection"`
	S3Key                     *string    `json:"s3_key,omitempty"`
	Status                    string     `json:"status"`
	ChunkCount                int        `json:"chunk_count"`
	FileName                  *string    `json:"file_name"`
	FileType                  *string    `json:"file_type"`
	CreatedAt                 time.Time  `json:"created_at"`
	UpdatedAt                 time.Time  `json:"updated_at"`
	CompletedAt               *time.Time `json:"completed_at"`
	LastError                 *string    `json:"last_error,omitempty"`
	IndexVisibility           string     `json:"index_visibility,omitempty"`
	IndexVisibilityObservedAt *time.Time `json:"index_visibility_observed_at,omitempty"`
	PDFCoverage               string     `json:"pdf_coverage,omitempty"`
	// TableRows is the number of rows of a CSV or TSV file or an Excel workbook, without the names
	// of its columns. It is nil for other documents, before completion, and when an older server omits it.
	TableRows *int `json:"table_rows,omitempty"`
	// Metadata holds stored caller metadata when requested. Numbers arrive as
	// float64, so an integer beyond 2^53 loses precision; a client built with
	// WithExactMetadataNumbers returns every number as a json.Number instead. It
	// is nil when not requested or omitted by an older server, and an empty
	// non-nil map when requested and nothing is stored.
	Metadata map[string]any `json:"metadata,omitzero"`
	// Extraction is nil when not requested or omitted by an older server.
	Extraction *DocumentExtraction `json:"extraction,omitempty"`
	// Ingestion is set for a document that is being processed when its status is read with one of
	// the Get methods. It is nil for a document in another status, in a listing, and when an older
	// server omits it.
	Ingestion *DocumentIngestion `json:"ingestion,omitempty"`
}

// DocumentPage contains ordered document summaries and an optional continuation cursor.
type DocumentPage struct {
	Documents []DocumentSummary `json:"documents"`
	Count     int               `json:"count"`
	NextAfter *string           `json:"next_after"`
}

// DocumentIncarnationSummary includes a document's stable incarnation.
type DocumentIncarnationSummary struct {
	DocumentSummary
	Incarnation string `json:"incarnation,omitempty"`
}

// DocumentIncarnationPage contains ordered summaries with their incarnations.
type DocumentIncarnationPage struct {
	Documents []DocumentIncarnationSummary `json:"documents"`
	Count     int                          `json:"count"`
	NextAfter *string                      `json:"next_after"`
}

// DeleteResponse reports deletion of a document and its related records.
type DeleteResponse struct {
	Deleted bool   `json:"deleted"`
	DocID   string `json:"doc_id"`
}

// FileURL is a temporary download address for an original file.
type FileURL struct {
	URL string `json:"url"`
	// ExpiresIn is the requested lifetime in seconds. The address can stop working sooner.
	ExpiresIn int `json:"expires_in"`
}

// ListDocuments retrieves one page of document summaries.
func (c *Client) ListDocuments(ctx context.Context, opts ListOptions) (*DocumentPage, error) {
	var response DocumentPage
	if err := c.listDocuments(ctx, opts, false, false, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// ListDocumentsWithIncarnation retrieves one page with each document's incarnation.
func (c *Client) ListDocumentsWithIncarnation(ctx context.Context, opts ListOptions) (*DocumentIncarnationPage, error) {
	var response DocumentIncarnationPage
	if err := c.listDocuments(ctx, opts, true, false, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// OutdatedDocuments yields, in ascending ID order, the completed documents that
// older extraction rules than the current ones produced, with their incarnations.
// Limit counts the documents that one request examines, not those it returns, so
// the iterator follows the pages until the server reports the last one. A zero
// Limit uses the largest page: 1000, or 100 with IncludeMetadata. An error ends the
// iteration; to continue after it, set After to the last document received. A
// server without this filter is reported as an error, because it lists every document.
func (c *Client) OutdatedDocuments(ctx context.Context, opts ListOptions) iter.Seq2[DocumentIncarnationSummary, error] {
	if opts.Limit == 0 {
		opts.Limit = 1000
		if opts.IncludeMetadata {
			opts.Limit = 100
		}
	}
	opts.IncludeExtraction = true
	return func(yield func(DocumentIncarnationSummary, error) bool) {
		opts := opts
		for {
			var page DocumentIncarnationPage
			if err := c.listDocuments(ctx, opts, true, true, &page); err != nil {
				yield(DocumentIncarnationSummary{}, err)
				return
			}
			for _, doc := range page.Documents {
				if doc.Extraction == nil || !doc.Extraction.Outdated {
					yield(DocumentIncarnationSummary{}, errors.New("client: the server does not support the filter for outdated documents"))
					return
				}
				if !yield(doc, nil) {
					return
				}
			}
			if page.NextAfter == nil {
				return
			}
			if *page.NextAfter == opts.After {
				yield(DocumentIncarnationSummary{}, errors.New("client: the document listing does not advance"))
				return
			}
			opts.After = *page.NextAfter
		}
	}
}

func (c *Client) listDocuments(ctx context.Context, opts ListOptions, includeIncarnation, outdatedOnly bool, response any) error {
	if opts.Limit == 0 {
		opts.Limit = 100
	}
	query := url.Values{"limit": {strconv.Itoa(opts.Limit)}}
	if opts.After != "" {
		query.Set("after", opts.After)
	}
	if opts.Collection != "" {
		query.Set("collection", opts.Collection)
	}
	if includeIncarnation {
		query.Set("include_incarnation", "true")
	}
	if opts.IncludeIndexVisibility {
		query.Set("include_index_visibility", "true")
	}
	if opts.IncludePDFCoverage {
		query.Set("include_pdf_coverage", "true")
	}
	if opts.IncludeMetadata {
		query.Set("include_metadata", "true")
	}
	if opts.IncludeExtraction {
		query.Set("include_extraction", "true")
	}
	if outdatedOnly {
		query.Set("outdated_extraction", "true")
	}
	return c.documentRequest(ctx, "/documents?"+query.Encode(), response)
}

// GetDocument retrieves a document's ingestion status and summary.
func (c *Client) GetDocument(ctx context.Context, id string) (*DocumentSummary, error) {
	return c.getDocument(ctx, id)
}

// GetDocumentWithPDFCoverage retrieves the status and any recorded PDF coverage.
func (c *Client) GetDocumentWithPDFCoverage(ctx context.Context, id string) (*DocumentSummary, error) {
	return c.getDocument(ctx, id, "include_pdf_coverage")
}

// GetDocumentWithIndexVisibility retrieves a summary with its index visibility observation.
func (c *Client) GetDocumentWithIndexVisibility(ctx context.Context, id string) (*DocumentSummary, error) {
	return c.getDocument(ctx, id, "include_index_visibility")
}

// GetDocumentWithIndexVisibilityAndPDFCoverage requests both optional observations.
func (c *Client) GetDocumentWithIndexVisibilityAndPDFCoverage(ctx context.Context, id string) (*DocumentSummary, error) {
	return c.getDocument(ctx, id, "include_index_visibility", "include_pdf_coverage")
}

func (c *Client) getDocument(ctx context.Context, id string, projections ...string) (*DocumentSummary, error) {
	var response DocumentSummary
	if err := c.readDocument(ctx, id, &response, projections...); err != nil {
		return nil, err
	}
	return &response, nil
}

// DocumentOptions selects the optional fields of one document read. Each
// field is requested only when it is true.
type DocumentOptions struct {
	IncludeIncarnation     bool
	IncludeIndexVisibility bool
	IncludePDFCoverage     bool
	IncludeMetadata        bool
	IncludeExtraction      bool
}

// GetDocumentWithOptions retrieves the status summary with any combination of
// the optional fields. Incarnation is empty unless it was requested and the
// service returned it.
func (c *Client) GetDocumentWithOptions(ctx context.Context, id string, opts DocumentOptions) (*DocumentIncarnationSummary, error) {
	var projections []string
	if opts.IncludeIncarnation {
		projections = append(projections, "include_incarnation")
	}
	if opts.IncludeIndexVisibility {
		projections = append(projections, "include_index_visibility")
	}
	if opts.IncludePDFCoverage {
		projections = append(projections, "include_pdf_coverage")
	}
	if opts.IncludeMetadata {
		projections = append(projections, "include_metadata")
	}
	if opts.IncludeExtraction {
		projections = append(projections, "include_extraction")
	}
	return c.getDocumentWithIncarnation(ctx, id, projections...)
}

// GetDocumentWithIncarnation retrieves the status summary and its incarnation.
func (c *Client) GetDocumentWithIncarnation(ctx context.Context, id string) (*DocumentIncarnationSummary, error) {
	return c.getDocumentWithIncarnation(ctx, id, "include_incarnation")
}

// GetDocumentWithIncarnationAndPDFCoverage retrieves the status with both optional fields.
func (c *Client) GetDocumentWithIncarnationAndPDFCoverage(ctx context.Context, id string) (*DocumentIncarnationSummary, error) {
	return c.getDocumentWithIncarnation(ctx, id, "include_incarnation", "include_pdf_coverage")
}

func (c *Client) getDocumentWithIncarnation(ctx context.Context, id string, projections ...string) (*DocumentIncarnationSummary, error) {
	var response DocumentIncarnationSummary
	if err := c.readDocument(ctx, id, &response, projections...); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) readDocument(ctx context.Context, id string, response any, projections ...string) error {
	if err := requireDocumentID(id); err != nil {
		return err
	}
	path := "/documents/" + url.PathEscape(id)
	query := url.Values{}
	for _, projection := range projections {
		query.Set(projection, "true")
	}
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	return c.documentRequest(ctx, path, response)
}

// DeleteDocument removes a document and its stored chunks, vectors and original file.
func (c *Client) DeleteDocument(ctx context.Context, id string) (*DeleteResponse, error) {
	if err := requireDocumentID(id); err != nil {
		return nil, err
	}
	var response DeleteResponse
	if err := c.jsonRequest(ctx, http.MethodDelete, "/documents/"+url.PathEscape(id), nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// ErrDocumentIDRequired reports an empty document ID. A request that carried it
// would address the whole collection instead of one document, so the client
// never sends one.
var ErrDocumentIDRequired = errors.New("document ID is required")

func requireDocumentID(id string) error {
	if id == "" {
		return ErrDocumentIDRequired
	}
	return nil
}

// ErrInvalidIncarnation reports an incarnation that is not one canonical UUID.
// A request that carried it could be mistaken for an ID-only deletion, so the
// client never sends one.
var ErrInvalidIncarnation = errors.New("incarnation must be one canonical UUID")

// DeleteDocumentIncarnation removes only the document lifetime the caller
// observed. Save the value once from GetDocumentWithIncarnation or
// ListDocumentsWithIncarnation and send the same value on every attempt, including
// a retry after a lost response. The client never looks up the current value,
// never repeats the request and never falls back to an ID-only deletion, so
// send it only to a service that enforces the qualifier.
func (c *Client) DeleteDocumentIncarnation(ctx context.Context, id, incarnation string) (*DeleteResponse, error) {
	if err := requireDocumentID(id); err != nil {
		return nil, err
	}
	canonical, err := canonicalIncarnation(incarnation)
	if err != nil {
		return nil, err
	}
	var response DeleteResponse
	setIncarnation := func(req *http.Request) { req.Header.Set(incarnationHeader, canonical) }
	if err := c.jsonRequest(ctx, http.MethodDelete, "/documents/"+url.PathEscape(id), nil, &response, setIncarnation); err != nil {
		return nil, err
	}
	return &response, nil
}

// ReleaseHeldOfflineDeletion replays and releases a held document deletion on
// the offline service that owns the in-memory vector index.
func (c *Client) ReleaseHeldOfflineDeletion(ctx context.Context, id, incarnation string) (*DeleteResponse, error) {
	if err := requireDocumentID(id); err != nil {
		return nil, err
	}
	canonical, err := canonicalIncarnation(incarnation)
	if err != nil {
		return nil, err
	}
	var response DeleteResponse
	setIncarnation := func(req *http.Request) { req.Header.Set(incarnationHeader, canonical) }
	path := "/documents/" + url.PathEscape(id) + "?release_held=true"
	if err := c.jsonRequest(ctx, http.MethodDelete, path, nil, &response, setIncarnation); err != nil {
		return nil, err
	}
	return &response, nil
}

// incarnationHeader names the document lifetime a deletion addresses.
const incarnationHeader = "X-Document-Incarnation"

// canonicalIncarnation accepts exactly one hyphenated UUID and returns its lowercase form.
func canonicalIncarnation(value string) (string, error) {
	if len(value) != 36 {
		return "", ErrInvalidIncarnation
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return "", ErrInvalidIncarnation
			}
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return "", ErrInvalidIncarnation
		}
	}
	return strings.ToLower(value), nil
}

// DocumentFileURL retrieves a temporary download address without downloading the file.
func (c *Client) DocumentFileURL(ctx context.Context, id string) (*FileURL, error) {
	if err := requireDocumentID(id); err != nil {
		return nil, err
	}
	var response FileURL
	if err := c.jsonRequest(ctx, http.MethodGet, "/documents/"+url.PathEscape(id)+"/file", nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}
