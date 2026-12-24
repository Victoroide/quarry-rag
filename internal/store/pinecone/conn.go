package pinecone

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// ErrMetadataTooLarge marks metadata that exceeds the per-record limit.
var ErrMetadataTooLarge = errors.New("pinecone: record metadata exceeds 40960 bytes")

// ErrIndexShape marks a target with incompatible dimensions or distance metric.
var ErrIndexShape = errors.New("pinecone: index shape does not match configuration")

// IndexDimensionError reports an index of another dimension than configured. It
// matches ErrIndexShape.
type IndexDimensionError struct {
	Stored     int
	Configured int
}

func (e *IndexDimensionError) Error() string {
	return fmt.Sprintf("%s: index dimension %d does not match EMBEDDING_DIMENSIONS %d", ErrIndexShape, e.Stored, e.Configured)
}

func (e *IndexDimensionError) Unwrap() error { return ErrIndexShape }

type indexConn interface {
	UpsertVectors(context.Context, []*pinecone.Vector) (uint32, error)
	QueryByVectorValues(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error)
	DeleteVectorsByFilter(context.Context, *structpb.Struct) error
	DeleteVectorsByID(context.Context, []string) error
	DeleteAllVectorsInNamespace(context.Context) error
	FetchVectors(context.Context, []string) (*pinecone.FetchVectorsResponse, error)
	ListVectors(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error)
	Close() error
}

type sdkIndexConn struct{ *pinecone.IndexConnection }

func (c sdkIndexConn) DeleteVectorsByID(ctx context.Context, ids []string) error {
	return c.DeleteVectorsById(ctx, ids)
}

var _ indexConn = sdkIndexConn{}

type queryAttemptKey struct{}

func singleTransportAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, queryAttemptKey{}, new(atomic.Bool))
}

// gRPC can transparently retry a stream even with configured retries disabled.
// Its transport asks for per-RPC metadata before sending each stream. Refuse
// a second stream for the same budgeted attempt and let the caller count retries.
type queryAttemptCredentials struct{}

func (queryAttemptCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if sent, ok := ctx.Value(queryAttemptKey{}).(*atomic.Bool); ok && sent.Swap(true) {
		return nil, status.Error(codes.Unavailable, "pinecone: retry requires another query attempt")
	}
	return nil, nil
}

func (queryAttemptCredentials) RequireTransportSecurity() bool { return true }

type writerTransportKey struct{}

type writerTransportAttempt struct {
	sent atomic.Bool
}

type writerTransportCredentials struct{ sent *atomic.Bool }

func (c writerTransportCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if c.sent.Swap(true) {
		return nil, status.Error(codes.Unavailable, "pinecone: retry requires another writer attempt")
	}
	return nil, nil
}

// The counter contributes no credentials or headers to the request.
func (writerTransportCredentials) RequireTransportSecurity() bool { return false }

// WithSingleWriterTransport guards writer calls against transparent resends.
func WithSingleWriterTransport() grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any,
		conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if attempt, ok := ctx.Value(writerTransportKey{}).(*writerTransportAttempt); ok {
			opts = append(opts, grpc.PerRPCCredentials(writerTransportCredentials{&attempt.sent}))
		}
		return invoke(ctx, method, req, reply, conn, opts...)
	})
}

// defaultNamespace is the name Pinecone gives the empty namespace.
const defaultNamespace = "__default__"

// DispatchWriterMutation tracks one SDK mutation attempt in a namespace. The
// SDK exposes no request sequence number, so an accepted mutation is
// acknowledged without one and stays unsettled for the sender. Guarded writes and
// deletes over the HTTP data plane record theirs through dispatchWriterAttempt.
func DispatchWriterMutation(ctx context.Context, namespace string, op func(context.Context) error) error {
	return dispatchWriterAttempt(ctx, namespace, func(ctx context.Context) (uint64, bool, error) {
		return 0, false, op(ctx)
	})
}

// dispatchWriterAttempt tracks one provider mutation attempt in a namespace.
// send reports the request sequence number of an accepted mutation when the
// reply carries one; the acknowledged attempt records it.
func dispatchWriterAttempt(ctx context.Context, namespace string, send func(context.Context) (uint64, bool, error)) error {
	if !domain.HasExternalWriterDispatch(ctx) {
		_, _, err := send(ctx)
		return err
	}
	if namespace == "" {
		namespace = defaultNamespace
	}
	target := domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: namespace}
	return domain.DispatchExternalWriter(ctx, target, func(ctx context.Context) (domain.ExternalWriterReply, error) {
		transport := new(writerTransportAttempt)
		ctx = context.WithValue(ctx, writerTransportKey{}, transport)
		ctx = context.WithValue(ctx, mutationDeliveryKey{}, new(atomic.Bool))
		lsn, hasLSN, err := send(ctx)
		switch {
		case err == nil:
			reply := domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}
			if hasLSN {
				reply.RequestLSN, reply.HasLSN = lsn, true
			}
			return reply, nil
		case !domain.VectorMutationUncertain(definiteRejection(err)):
			return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}, err
		default:
			return domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}, err
		}
	})
}

type mutationDeliveryKey struct{}

type mutationDeliveryObserver struct{}

func (mutationDeliveryObserver) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (mutationDeliveryObserver) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (mutationDeliveryObserver) HandleConn(context.Context, stats.ConnStats) {}

func (mutationDeliveryObserver) HandleRPC(ctx context.Context, event stats.RPCStats) {
	if _, ok := event.(*stats.OutHeader); ok {
		if opened, ok := ctx.Value(mutationDeliveryKey{}).(*atomic.Bool); ok {
			opened.Store(true)
		}
	}
}

func classifyMutationDelivery(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoke(ctx, method, req, reply, conn, opts...)
	// All transparent attempts share the observation. After any outbound
	// headers, a failed RPC may have reached the provider. gRPC reports them in
	// the goroutine of the call, right after it queued them, so the call cannot
	// return in between, also when its deadline ends.
	if opened, ok := ctx.Value(mutationDeliveryKey{}).(*atomic.Bool); ok && !opened.Load() {
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded:
			return domain.RejectedVectorMutation(err)
		}
	}
	return err
}

func (p *Client) mutate(ctx context.Context, deletes bool, op func(context.Context) error) error {
	if !domain.IsTrackedVectorMutation(ctx) {
		if !domain.ObservingVectorOutcome(ctx) {
			return p.do(ctx, p.maxAttempts, op)
		}
		// An observer keeps the automatic retries but learns of every attempt
		// that may have reached the provider, including one a later success hides.
		return p.do(ctx, p.maxAttempts, func(attemptCtx context.Context) error {
			err := definiteRejection(op(context.WithValue(attemptCtx, mutationDeliveryKey{}, new(atomic.Bool))))
			domain.NoteVectorAttempt(ctx, err)
			return err
		})
	}
	rpcCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return domain.DispatchVectorMutation(rpcCtx, deletes, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return domain.RejectedVectorMutation(err)
		}
		return definiteRejection(op(context.WithValue(ctx, mutationDeliveryKey{}, new(atomic.Bool))))
	})
}

// definiteRejection marks the provider answers that prove the mutation did not
// run. Tracked and observed mutations classify their errors the same way, so a
// cleanup is never held for an attempt that could not have executed.
func definiteRejection(err error) error {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.Unimplemented, codes.FailedPrecondition, codes.Unauthenticated, codes.PermissionDenied:
		return domain.RejectedVectorMutation(err)
	default:
		return err
	}
}

func (p *Client) do(ctx context.Context, attempts int, op func(context.Context) error) error {
	if attempts < 1 {
		return errors.New("pinecone: attempts must be positive")
	}
	backoff := 200 * time.Millisecond
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, p.timeout)
		err := op(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryable(err) || attempt == attempts-1 {
			return err
		}
		// Retry timing does not require cryptographic randomness.
		timer := time.NewTimer(time.Duration(rand.Int64N(int64(backoff) + 1))) // #nosec G404
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(5*time.Second, 2*backoff)
	}
	return nil
}

// Throttled reports whether the index refused a request for its rate.
func Throttled(err error) bool {
	return status.Code(err) == codes.ResourceExhausted && !isFetchReceiveSizeError(err)
}

// Retryable reports whether the same request can succeed later. A caller that sets the attempts of the client to
// one repeats its requests itself.
func Retryable(err error) bool { return retryable(err) }

func retryable(err error) bool {
	// The same IDs produce the same reply, so a refused size never fits on retry.
	if isFetchReceiveSizeError(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.ResourceExhausted, codes.Aborted, codes.Internal, codes.DeadlineExceeded:
		return true
	default:
		return false
	}
}

func validateIndex(idx *pinecone.Index, cfg *config.Config) error {
	if idx == nil {
		return errors.New("pinecone: missing index description")
	}
	if idx.Dimension == nil {
		return errors.New("pinecone: missing index dimension")
	}
	if int64(*idx.Dimension) != int64(cfg.EmbeddingDimensions) {
		return &IndexDimensionError{Stored: int(*idx.Dimension), Configured: cfg.EmbeddingDimensions}
	}
	if idx.Metric != pinecone.Cosine {
		return fmt.Errorf("%w: index metric must be cosine, got %q", ErrIndexShape, idx.Metric)
	}
	if idx.Status == nil || !idx.Status.Ready {
		return errors.New("pinecone: index is not ready")
	}
	return nil
}
