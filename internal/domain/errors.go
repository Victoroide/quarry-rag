package domain

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ErrDocumentExists indicates that a document identity is already stored.
var ErrDocumentExists = errors.New("document already exists")

// ErrUpstreamThrottled indicates temporary capacity exhaustion at a provider.
var ErrUpstreamThrottled = errors.New("upstream service is busy")

type throttled struct{ wait time.Duration }

func (throttled) Error() string { return ErrUpstreamThrottled.Error() }

func (throttled) Unwrap() error { return ErrUpstreamThrottled }

// UpstreamThrottled is ErrUpstreamThrottled with the wait the provider asked for,
// or zero when it named none. The text is that of ErrUpstreamThrottled.
func UpstreamThrottled(wait time.Duration) error { return throttled{max(0, wait)} }

// ModelThrottled marks err with ErrUpstreamThrottled, without a wait and without
// changing its text.
func ModelThrottled(err error) error { return classified{err, ErrUpstreamThrottled} }

// ThrottledWait returns the wait a provider asked for in err, or zero.
func ThrottledWait(err error) time.Duration {
	var t throttled
	if errors.As(err, &t) {
		return t.wait
	}
	return 0
}

// ErrModelRejected indicates that the model provider refused the request
// itself, so the same request fails until the configuration changes.
var ErrModelRejected = errors.New("model provider rejected the request")

// StatusRejected reports whether an HTTP status says that a provider refused the
// request itself: a client error, except the ones that a later identical request
// can pass (408, 409 and 429) and a failure inside the model (424).
func StatusRejected(code int) bool {
	if code < http.StatusBadRequest || code >= http.StatusInternalServerError {
		return false
	}
	switch code {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusFailedDependency, http.StatusTooManyRequests:
		return false
	}
	return true
}

// ErrPromptTooLong marks an ErrModelRejected whose prompt does not fit the context
// window of the model, so a shorter prompt can pass.
var ErrPromptTooLong = errors.New("prompt does not fit the context window of the model")

// PromptTooLong marks err with ErrPromptTooLong without changing its text.
func PromptTooLong(err error) error { return classified{err, ErrPromptTooLong} }

// ErrEmbeddingRejected is the ErrModelRejected of an embedding request.
var ErrEmbeddingRejected = fmt.Errorf("embedding: %w", ErrModelRejected)

// ErrEmbeddingInputRefused is the ErrEmbeddingRejected of a request whose input the
// provider does not accept, so the same input is refused again.
var ErrEmbeddingInputRefused = fmt.Errorf("input: %w", ErrEmbeddingRejected)

// ErrModelFailed indicates that a request to a model provider brought no usable
// answer, for a reason that does not depend on the request.
var ErrModelFailed = errors.New("request to the model provider failed")

type classified struct {
	error
	class error
}

func (e classified) Unwrap() []error { return []error{e.class, e.error} }

// RejectedEmbedding marks err with ErrEmbeddingRejected. The text does not change,
// because ingestion stores it as the failure reason of the document.
func RejectedEmbedding(err error) error { return classified{err, ErrEmbeddingRejected} }

// RefusedEmbeddingInput marks err with ErrEmbeddingInputRefused. The text does not
// change, because ingestion stores it as the failure reason of the document.
func RefusedEmbeddingInput(err error) error { return classified{err, ErrEmbeddingInputRefused} }

// ModelFailed marks err with ErrModelFailed without changing its text.
func ModelFailed(err error) error { return classified{err, ErrModelFailed} }

// ErrStoreUnreachable indicates that a connection to the metadata database could
// not be opened. A store error that reports it carries no host, port or user.
var ErrStoreUnreachable = errors.New("store unreachable")

// ErrCredentialsUnavailable indicates that the AWS SDK could not obtain
// credentials, so no request reached the service.
var ErrCredentialsUnavailable = errors.New("AWS credentials unavailable")

// CredentialsUnavailable marks err with ErrCredentialsUnavailable without changing its text.
func CredentialsUnavailable(err error) error { return classified{err, ErrCredentialsUnavailable} }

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
