package client

import (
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

// QueryRequest selects the question, retrieval mode and authorized document scope.
// A nil allowlist is unrestricted; a non-nil empty allowlist denies all documents.
// DocumentSetID names a document set owned by the authenticated subject, which
// the service accepts only when it enabled document sets. The set narrows the
// scope and grants no access. An empty value sends no reference.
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

	DocumentSetID string `json:"document_set_id,omitempty"`
}

// MarshalJSON preserves an explicitly empty authorization scope.
func (q QueryRequest) MarshalJSON() ([]byte, error) {
	type request QueryRequest
	var ids *[]string
	if q.AllowedDocumentIDs != nil {
		ids = &q.AllowedDocumentIDs
	}
	return json.Marshal(struct {
		request
		AllowedDocumentIDs *[]string `json:"allowed_document_ids,omitempty"`
	}{request(q), ids})
}

// ScoredChunkResponse contains retrieved evidence and its similarity score.
// FileName is text supplied by whoever uploaded the document. It is empty unless
// the request set IncludeFileName and the document has a stored name of at most
// 1,024 bytes.
type ScoredChunkResponse struct {
	DocID       string   `json:"doc_id"`
	DocType     string   `json:"doc_type"`
	FileName    string   `json:"file_name,omitempty"`
	ChunkIndex  int      `json:"chunk_index"`
	Score       float64  `json:"score"`
	Text        string   `json:"text"`
	Kind        string   `json:"kind,omitempty"`
	Quality     string   `json:"quality,omitempty"`
	Pages       []int    `json:"pages,omitzero"`
	TableIDs    []string `json:"table_ids,omitzero"`
	RowIDs      []string `json:"row_ids,omitzero"`
	Excerpt     int      `json:"excerpt,omitempty"`
	Truncated   bool     `json:"truncated,omitempty"`
	RerankScore *float64 `json:"rerank_score,omitempty"`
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
