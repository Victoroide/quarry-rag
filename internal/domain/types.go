// Package domain defines the core data types shared across the RAG pipeline.
package domain

// MaxContentBytes bounds decoded document text.
const MaxContentBytes = 1_000_000

// SlideBreak stands in the stored text of a presentation between two slides, and in that
// of a scan read by Tika between two pages. XML 1.0 does not allow the form feed, so the
// text of a slide or page cannot contain it.
const SlideBreak = "\n\n\f"

// DefaultDocType is used when a caller omits the document label.
const DefaultDocType = "document"

// DocumentID uniquely identifies an ingested document.
type DocumentID string

// DocumentRef is a lightweight document record for reconciliation listings.
type DocumentRef struct {
	ID      string  `json:"document_id"`
	DocType string  `json:"doc_type"`
	S3Key   *string `json:"s3_key,omitempty"`
}

// ChunkID uniquely identifies a chunk within a document.
type ChunkID string

// Chunk represents a segment of a document with its embedding.
type Chunk struct {
	ID         ChunkID        `json:"id"`
	DocumentID DocumentID     `json:"document_id"`
	Index      int            `json:"chunk_index"`
	Text       string         `json:"text"`
	TokenCount int            `json:"token_count"`
	Embedding  []float32      `json:"embedding,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	// TableRows is set for a chunk of a table. The total is known only to a chunk that was
	// read with its document.
	TableRows *TableRows `json:"-"`
	// SheetLine is set for a chunk with rows of a workbook whose table has a sheet with a name or titles.
	SheetLine *SheetLine `json:"-"`
	// VectorIncarnation binds an untagged vector to its write-time document identity.
	VectorIncarnation string `json:"-"`
	RevisionID        string `json:"-"`
	VectorID          string `json:"-"`
}

// Document represents an ingested document with metadata.
type Document struct {
	Incarnation    string         `json:"-"`
	ID             DocumentID     `json:"id"`
	Content        string         `json:"content"`
	ContentPreview string         `json:"content_preview,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	Fingerprint    string         `json:"fingerprint"`
	ChunkCount     int            `json:"chunk_count"`
	FileName       *string        `json:"file_name,omitempty"`
	FileType       *string        `json:"file_type,omitempty"`
	S3Key          *string        `json:"s3_key,omitempty"`
	TextSource     string         `json:"text_source,omitempty"`
	// EmbeddedName is the name that the vectors of the document hold beside the text of
	// each chunk. It is empty if they come from the text alone.
	EmbeddedName string `json:"-"`
	// WithoutSheetLines is set for a workbook that was cut without the lines of its sheets.
	WithoutSheetLines bool `json:"-"`
}

// EmbeddingInput is the text that a chunk is embedded as: the name of its document, a line
// break and its own text. Without a name it is the text alone.
func EmbeddingInput(name, text string) string {
	if name == "" {
		return text
	}
	return name + "\n" + text
}

// TokenUsage tracks token consumption from Bedrock calls.
type TokenUsage struct {
	InputTokens  int32 `json:"input_tokens"`
	OutputTokens int32 `json:"output_tokens"`
	TotalTokens  int32 `json:"total_tokens"`
}

// ScoredChunk pairs a chunk with its similarity score from vector search.
type ScoredChunk struct {
	// ObservedIncarnation records the document lifetime verified by PostgreSQL.
	ObservedIncarnation string `json:"-"`
	// FileName is the stored name read with the row that verified this hit. It is
	// empty unless the request asked for file names, and never comes from a
	// vector store.
	FileName string `json:"-"`
	// SearchSnapshot is the PostgreSQL snapshot of the search that found this hit.
	// It is empty for a hit of a hosted index.
	SearchSnapshot string `json:"-"`
	// ObservedSnapshot is the PostgreSQL snapshot taken before the search that
	// returned this historical untagged hit.
	ObservedSnapshot string   `json:"-"`
	Chunk            Chunk    `json:"chunk"`
	Score            float64  `json:"score"`
	Namespace        string   `json:"namespace,omitempty"`
	RerankScore      *float64 `json:"rerank_score,omitempty"`
	// Joined orders hits that a search for vectors and one for words found together, the
	// highest first. It is 0 if the vectors searched alone; the score orders the hits then.
	Joined float64 `json:"-"`
	// MatchedBy names the searches that found the hit. It is empty if the vectors searched
	// alone.
	MatchedBy []string `json:"matched_by,omitempty"`
}
