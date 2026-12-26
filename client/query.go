package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
)

// AnswerMode selects what the service returns after retrieval.
type AnswerMode string

// Supported answer modes and evidence completion reason.
const (
	AnswerModeGenerated AnswerMode = "generated"
	AnswerModeEvidence  AnswerMode = "evidence"

	// FinishReasonEvidenceOnly reports completion with selected evidence.
	FinishReasonEvidenceOnly = "evidence_only"
)

// MetadataCondition compares one top-level field of the stored metadata of a
// document with Value. Op is "eq" or "in" (the field equals the value, or one
// of a list of 1 to 20 values) or "gte" or "lte" (the field is of the same type
// and not smaller, or not larger). A value is a string, a number or a boolean,
// and a list only for "in". Types never convert, so "2024" is not 2024, and text
// is compared exactly, with upper and lower case. A field that holds a list
// matches when one of its values does, and a document without the field never
// matches. Use json.Number for a number whose digits a float64 cannot keep. The
// service checks the condition and refuses a wrong one with a validation error.
type MetadataCondition struct {
	Key   string `json:"key"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

// UnmarshalJSON keeps every number as a json.Number, so that the digits of a
// condition survive a round trip.
func (c *MetadataCondition) UnmarshalJSON(data []byte) error {
	type condition MetadataCondition
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode((*condition)(c))
}

// QueryRequest selects the question, retrieval mode and authorized document scope.
// A nil allowlist is unrestricted; a non-nil empty allowlist denies all documents.
// DocumentSetID names a document set owned by the authenticated subject, which
// the service accepts only when it enabled document sets. The set narrows the
// scope and grants no access. An empty value sends no reference.
// FilterMetadata limits the query to documents whose stored metadata satisfies
// every condition, from 1 to 8. It only narrows the scope, as a collection
// does, and is not access control. A nil list sends nothing; an empty list is
// sent, and the service refuses it. A condition on a key that no document
// has matches nothing, so check QueryResponse.FilterMatched. An older server
// refuses the field with a validation error. With Pinecone and in offline mode,
// a filter that matches too many documents gets the code "scope_too_large".
type QueryRequest struct {
	Query            string     `json:"query"`
	Mode             string     `json:"mode,omitempty"`
	AnswerMode       AnswerMode `json:"answer_mode,omitempty"`
	FilterDocType    string     `json:"filter_doc_type,omitempty"`
	MaxChunks        int        `json:"max_chunks,omitempty"`
	IncludeCitations bool       `json:"include_citations,omitempty"`
	PreserveCode     bool       `json:"preserve_code,omitempty"`
	// IncludeFileName asks for the stored file name of each scored chunk's
	// document. A server without this option rejects the request.
	IncludeFileName    bool     `json:"include_file_name,omitempty"`
	AllowedDocumentIDs []string `json:"allowed_document_ids,omitzero"`

	Collection string `json:"collection,omitempty"`

	FilterMetadata []MetadataCondition `json:"filter_metadata,omitempty"`

	DocumentSetID string `json:"document_set_id,omitempty"`
}

// MarshalJSON preserves an explicitly empty authorization scope and an empty
// list of metadata conditions, which the service refuses.
func (q QueryRequest) MarshalJSON() ([]byte, error) {
	type request QueryRequest
	var ids *[]string
	if q.AllowedDocumentIDs != nil {
		ids = &q.AllowedDocumentIDs
	}
	var conditions *[]MetadataCondition
	if q.FilterMetadata != nil {
		conditions = &q.FilterMetadata
	}
	return json.Marshal(struct {
		request
		AllowedDocumentIDs *[]string            `json:"allowed_document_ids,omitempty"`
		FilterMetadata     *[]MetadataCondition `json:"filter_metadata,omitempty"`
	}{request(q), ids, conditions})
}

// ScoredChunkResponse contains retrieved evidence and its similarity score.
// FileName is text supplied by whoever uploaded the document. It is empty unless
// the request set IncludeFileName and the document has a stored name of at most
// 1,024 bytes.
type ScoredChunkResponse struct {
	DocID      string  `json:"doc_id"`
	DocType    string  `json:"doc_type"`
	FileName   string  `json:"file_name,omitempty"`
	ChunkIndex int     `json:"chunk_index"`
	Score      float64 `json:"score"`
	Text       string  `json:"text"`
	Kind       string  `json:"kind,omitempty"`
	Quality    string  `json:"quality,omitempty"`
	// Pages counts from one: the pages of an analyzed PDF file, or the slides of a
	// PowerPoint file.
	Pages       []int    `json:"pages,omitzero"`
	TableIDs    []string `json:"table_ids,omitzero"`
	RowIDs      []string `json:"row_ids,omitzero"`
	Excerpt     int      `json:"excerpt,omitempty"`
	Truncated   bool     `json:"truncated,omitempty"`
	RerankScore *float64 `json:"rerank_score,omitempty"`
	// MatchedBy names the searches that found the chunk, "vector", "words" or both. It is
	// empty if the server searched by vectors alone.
	MatchedBy []string `json:"matched_by,omitempty"`
	// TableRows is set for a chunk with rows of a CSV or TSV file or a workbook, which counts
	// them through all its tables. An older server omits it.
	TableRows *TableRows `json:"table_rows,omitempty"`
	// TableHeading holds the name of the sheet and the titles of the table that a chunk of a workbook
	// has rows of, in one line of at most 1,024 bytes. It is text from the file. An older server omits
	// it, and so does a document that was stored before the release with this field.
	TableHeading string `json:"table_heading,omitempty"`
}

// TableRows tells which rows of a table a stored chunk holds, counted from 1 without the names of
// the columns, and how many the table has. The Text of an answer can show fewer: it is a preview
// unless the answer mode is evidence. A row that is divided between chunks counts in each.
type TableRows struct {
	First int `json:"first"`
	Last  int `json:"last"`
	Total int `json:"total"`
}

// CitationResponse links an answer marker to an excerpt and its lexical check.
type CitationResponse struct {
	Excerpt    int     `json:"excerpt"`
	DocID      string  `json:"doc_id"`
	ChunkIndex int     `json:"chunk_index"`
	Offset     int     `json:"offset"`
	Verified   bool    `json:"verified"`
	Overlap    float64 `json:"overlap"`
	// UnmatchedNumbers lists the numbers before the marker, as written, that no
	// excerpt cited there contains. The field is absent when there are none.
	UnmatchedNumbers []string         `json:"unmatched_numbers,omitempty"`
	Support          *CitationSupport `json:"support,omitempty"`
	// TableHeading is that of the cited chunk, as in ScoredChunkResponse.
	TableHeading string `json:"table_heading,omitempty"`
}

// CitationSupportStatus is the calibrated assessment against the evidence set.
type CitationSupportStatus string

// Semantic citation assessment outcomes.
const (
	CitationSupported    CitationSupportStatus = "supported"
	CitationContradicted CitationSupportStatus = "contradicted"
	CitationInsufficient CitationSupportStatus = "insufficient"
	CitationUnchecked    CitationSupportStatus = "unchecked"
)

// CitationSupport reports the status and one-based synthesis excerpt numbers.
type CitationSupport struct {
	Status   CitationSupportStatus `json:"status"`
	Method   string                `json:"method"`
	Version  string                `json:"version"`
	Evidence []int                 `json:"evidence"`
}

// CitationCoverage counts generated sentences and those that have valid markers.
type CitationCoverage struct {
	Sentences      int `json:"sentences"`
	CitedSentences int `json:"cited_sentences"`
}

// TokenUsage reports synthesis usage.
type TokenUsage struct {
	InputTokens  int32 `json:"input_tokens"`
	OutputTokens int32 `json:"output_tokens"`
	TotalTokens  int32 `json:"total_tokens"`
}

// QueryResponse contains the answer, retrieved evidence and synthesis diagnostics.
// FilterMatched is set only for a request with FilterMetadata. It is false when
// no document in scope satisfies the conditions, for example because of a
// misspelled key, and true when at least one does.
type QueryResponse struct {
	FinishReason     string                `json:"finish_reason,omitempty"`
	Answer           string                `json:"answer"`
	Mode             string                `json:"mode"`
	ChunksUsed       int                   `json:"chunks_used"`
	ContextChunks    int                   `json:"context_chunks,omitempty"`
	ContextTokens    int                   `json:"context_tokens,omitempty"`
	CountMethod      string                `json:"count_method,omitempty"`
	ModelInputTokens int                   `json:"model_input_tokens,omitempty"`
	EarlyExit        bool                  `json:"early_exit,omitempty"`
	FilterMatched    *bool                 `json:"filter_matched,omitempty"`
	StageTimings     map[string]int64      `json:"stage_timings_ms,omitempty"`
	TokenUsage       TokenUsage            `json:"token_usage"`
	ScoredChunks     []ScoredChunkResponse `json:"scored_chunks"`
	Citations        []CitationResponse    `json:"citations,omitzero"`
	CitationCoverage *CitationCoverage     `json:"citation_coverage,omitempty"`
}

// RequestOption configures an individual HTTP request.
type RequestOption func(*http.Request)

// WithAcceptLanguage sets the language preferences for a no-evidence answer.
func WithAcceptLanguage(tag string) RequestOption {
	return func(req *http.Request) {
		req.Header.Set("Accept-Language", tag)
	}
}

// Query answers a question using indexed evidence in the requested scope.
// A query changes nothing, so it can be sent again. An [*APIError] with the
// code "evidence_changed" and a RetryAfter says that documents changed while it
// ran; a repeat after that wait runs on the current documents.
func (c *Client) Query(ctx context.Context, req QueryRequest, opts ...RequestOption) (*QueryResponse, error) {
	var response QueryResponse
	if err := c.jsonRequest(ctx, http.MethodPost, "/query", req, &response, opts...); err != nil {
		return nil, err
	}
	return &response, nil
}
