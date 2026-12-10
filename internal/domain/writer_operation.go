package domain

import (
	"context"
	"regexp"
)

type externalWriterDispatchKey struct{}

// Providers that receive writer mutations.
const (
	ExternalWriterProviderPinecone = "pinecone"
	ExternalWriterProviderS3       = "s3"
)

// ExternalWriterTarget names what one physical provider request mutates.
type ExternalWriterTarget struct {
	Provider string
	// Namespace is the Pinecone namespace. It is unused for other providers.
	Namespace string
}

// ExternalWriterOutcome is what the sender learned about one provider request.
type ExternalWriterOutcome uint8

const (
	// ExternalWriterNotSent means no connection carried the request.
	ExternalWriterNotSent ExternalWriterOutcome = iota + 1
	// ExternalWriterRejected means the provider answered that it refused the request.
	ExternalWriterRejected
	// ExternalWriterAcknowledged means the provider accepted the request.
	ExternalWriterAcknowledged
	// ExternalWriterUnconfirmed means the request may have been applied, or may
	// still be applied, without a usable answer.
	ExternalWriterUnconfirmed
)

// ExternalWriterReply is the evidence of one provider request.
type ExternalWriterReply struct {
	Outcome ExternalWriterOutcome
	// RequestLSN is the sequence number a Pinecone data plane assigned to an
	// acknowledged mutation. It is meaningful only when HasLSN is set.
	RequestLSN uint64
	HasLSN     bool
	// RequestID is the S3 request identifier of the reply.
	RequestID string
}

var writerRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// ValidWriterRequestID reports whether a provider request identifier can be
// recorded. Other values are dropped rather than recorded.
func ValidWriterRequestID(id string) bool { return writerRequestIDPattern.MatchString(id) }

// ExternalWriterAttempt performs one physical provider request and reports
// what it learned. An error does not imply an outcome: the reply decides.
type ExternalWriterAttempt func(context.Context) (ExternalWriterReply, error)

// WithExternalWriterDispatch binds provider attempts to an enrolled operation.
func WithExternalWriterDispatch(ctx context.Context, dispatch func(context.Context, ExternalWriterTarget, ExternalWriterAttempt) error) context.Context {
	return context.WithValue(ctx, externalWriterDispatchKey{}, dispatch)
}

// HasExternalWriterDispatch reports whether provider attempts need settlement.
func HasExternalWriterDispatch(ctx context.Context) bool {
	return ctx.Value(externalWriterDispatchKey{}) != nil
}

// DispatchExternalWriter records a physical provider attempt when enrolled and
// otherwise runs it directly.
func DispatchExternalWriter(ctx context.Context, target ExternalWriterTarget, attempt ExternalWriterAttempt) error {
	if dispatch, ok := ctx.Value(externalWriterDispatchKey{}).(func(context.Context, ExternalWriterTarget, ExternalWriterAttempt) error); ok {
		return dispatch(ctx, target, attempt)
	}
	_, err := attempt(ctx)
	return err
}

// DispatchExternalWriterResult records an attempt and transfers its result
// to the caller. The caller owns any resources in the returned value.
func DispatchExternalWriterResult[T any](ctx context.Context, target ExternalWriterTarget,
	attempt func(context.Context) (T, ExternalWriterReply, error)) (T, error) {
	var result T
	err := DispatchExternalWriter(ctx, target, func(ctx context.Context) (ExternalWriterReply, error) {
		value, reply, err := attempt(ctx)
		result = value
		return reply, err
	})
	return result, err
}
