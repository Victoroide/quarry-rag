package pinecone

import (
	"context"
	"fmt"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
)

// dispatchPlaneDelete sends one journaled delete attempt over the HTTP data
// plane, ignoring a missing target as the gRPC deletes do.
func dispatchPlaneDelete(ctx context.Context, plane *visibilityPlane, request visibilityDelete) error {
	return ignoreNotFound(dispatchWriterAttempt(ctx, request.Namespace, func(ctx context.Context) (uint64, bool, error) {
		return plane.deleteForWriter(ctx, request)
	}))
}

// WriterDeletePlane sends journaled deletes over the HTTP data plane for a
// maintenance command that owns its own index connection. Each batch is a
// single attempt, as on the single-attempt transport of such a command.
type WriterDeletePlane struct{ plane *visibilityPlane }

// NewWriterDeletePlane pins the plane to the host of a serverless index
// description.
func NewWriterDeletePlane(idx *pinecone.Index, apiKey string) (*WriterDeletePlane, error) {
	plane, err := newVisibilityPlane(idx, apiKey, 1)
	if err != nil {
		return nil, err
	}
	return &WriterDeletePlane{plane: plane}, nil
}

// DeleteIDs removes vectors by ID from a namespace in batches of 1000.
func (p *WriterDeletePlane) DeleteIDs(ctx context.Context, namespace string, ids []string) error {
	for start := 0; start < len(ids); start += 1000 {
		batch := ids[start:min(start+1000, len(ids))]
		if err := p.delete(ctx, visibilityDelete{IDs: batch, Namespace: namespace}); err != nil {
			return fmt.Errorf("pinecone: delete %d vectors from namespace %q: %w", len(batch), namespace, err)
		}
	}
	return nil
}

// DeleteAll removes every vector of a namespace.
func (p *WriterDeletePlane) DeleteAll(ctx context.Context, namespace string) error {
	if err := p.delete(ctx, visibilityDelete{DeleteAll: true, Namespace: namespace}); err != nil {
		return fmt.Errorf("pinecone: delete all vectors in namespace %q: %w", namespace, err)
	}
	return nil
}

// delete attempts one request unless the caller has already given up.
func (p *WriterDeletePlane) delete(ctx context.Context, request visibilityDelete) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return dispatchPlaneDelete(ctx, p.plane, request)
}
