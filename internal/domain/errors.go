package domain

import (
	"errors"
	"fmt"
)

// ErrDocumentExists indicates that a document identity is already stored.
var ErrDocumentExists = errors.New("document already exists")

// ErrUpstreamThrottled indicates temporary capacity exhaustion at a provider.
var ErrUpstreamThrottled = errors.New("upstream service is busy")

// ErrModelRejected indicates that the model provider refused the request
// itself, so the same request fails until the configuration changes.
var ErrModelRejected = errors.New("model provider rejected the request")

// ErrEmbeddingRejected is the ErrModelRejected of an embedding request.
var ErrEmbeddingRejected = fmt.Errorf("embedding: %w", ErrModelRejected)

type embeddingRejection struct{ error }

func (e embeddingRejection) Unwrap() []error { return []error{ErrEmbeddingRejected, e.error} }

// RejectedEmbedding marks err with ErrEmbeddingRejected. The text does not change,
// because ingestion stores it as the failure reason of the document.
func RejectedEmbedding(err error) error { return embeddingRejection{err} }

// ErrUpstreamTimeout indicates that a provider gave up on the request because it took too long.
var ErrUpstreamTimeout = errors.New("upstream service timed out")

// ErrEmbeddingModelLimit indicates that the provider reported an input window violation.
var ErrEmbeddingModelLimit = errors.New("embedding model rejected the input length")

// ErrEmbeddingDenied indicates that the provider refused permission to embed.
var ErrEmbeddingDenied = errors.New("embedding provider denied the request")

// ErrWritersFrozen indicates that document writes are paused for a vector migration.
var ErrWritersFrozen = errors.New("document writes are frozen for a vector migration")

// ErrGenerationMismatch indicates that this replica serves a vector generation
// other than the active one.
var ErrGenerationMismatch = errors.New("replica vector generation is not the active generation")

// ErrAuthzModeMismatch indicates that this replica's configured authorization
// mode does not match the mode recorded on the corpus.
var ErrAuthzModeMismatch = errors.New("authorization mode does not match the corpus")
