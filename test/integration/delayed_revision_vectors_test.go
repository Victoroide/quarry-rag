package integration

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pc "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"google.golang.org/protobuf/types/known/structpb"
)

type delayedVectorOperation string

const (
	startupCleanup  delayedVectorOperation = "startup cleanup"
	upsert          delayedVectorOperation = "upsert"
	terminalCleanup delayedVectorOperation = "terminal cleanup"
)

type delayedVectorMode string

const (
	lateEffect     delayedVectorMode = "late effect"
	canceledEffect delayedVectorMode = "canceled effect"
)

type revisionVectorIdentity struct {
	documentID domain.DocumentID
	revision   string
	attempt    string
}

func chunkVectorIdentity(chunk domain.Chunk) revisionVectorIdentity {
	revision, _ := chunk.Metadata[domain.VectorRevisionKey].(string)
	attempt, _ := chunk.Metadata[domain.VectorAttemptKey].(string)
	return revisionVectorIdentity{documentID: chunk.DocumentID, revision: revision, attempt: attempt}
}

type delayedVectorCall struct {
	operation delayedVectorOperation
	identity  revisionVectorIdentity
}

type delayedVectorResult struct {
	call    delayedVectorCall
	invoked bool
	err     error
	cause   error
}

// delayedRevisionVectors is an index that holds back one request of the real adapter: the first upsert,
// or the first delete. Each request keeps the target that it was sent with.
type delayedRevisionVectors struct {
	*pc.MemoryIndex
	operation          delayedVectorOperation
	mode               delayedVectorMode
	entered            chan delayedVectorCall
	proceed            chan struct{}
	finished           chan delayedVectorResult
	dispatched         bool
	repeatedDispatch   bool
	unqualifiedDeletes int
}

// indexDriver returns the real adapter for index.
func indexDriver(index pc.IndexConn) *pc.Driver {
	return pc.NewDriver(pc.NewClientForIndex(index, &config.Config{
		PineconeUpsertBatchSize: 100, PineconeTimeout: 10 * time.Second, PineconeMaxAttempts: 1, EmbeddingDimensions: 2,
	}, "index"))
}

func (v *delayedRevisionVectors) delay(ctx context.Context, call delayedVectorCall, apply func() error) error {
	if v.dispatched {
		v.repeatedDispatch = true
		return errors.New("worker repeated a delayed vector dispatch")
	}
	v.dispatched = true
	v.entered <- call
	if v.mode == canceledEffect {
		<-ctx.Done()
		err := ctx.Err()
		v.finished <- delayedVectorResult{call: call, err: err, cause: context.Cause(ctx)}
		return err
	}
	// An accepted provider call can apply its effect after the lease is lost.
	<-v.proceed
	err := apply()
	v.finished <- delayedVectorResult{call: call, invoked: true, err: err}
	return err
}

func (v *delayedRevisionVectors) UpsertVectors(ctx context.Context, vectors []*pinecone.Vector) (uint32, error) {
	if v.operation != upsert {
		return v.MemoryIndex.UpsertVectors(ctx, vectors)
	}
	var count uint32
	err := v.delay(ctx, delayedVectorCall{operation: upsert, identity: idVectorIdentity(vectors[0].Id)}, func() (err error) {
		count, err = v.MemoryIndex.UpsertVectors(ctx, vectors)
		return err
	})
	return count, err
}

func (v *delayedRevisionVectors) DeleteVectorsByID(ctx context.Context, ids []string) error {
	return v.delayDelete(ctx, idVectorIdentity(ids[0]), func() error { return v.MemoryIndex.DeleteVectorsByID(ctx, ids) })
}

func (v *delayedRevisionVectors) DeleteVectorsByFilter(ctx context.Context, filter *structpb.Struct) error {
	equal := func(key string) string {
		return filter.GetFields()[key].GetStructValue().GetFields()["$eq"].GetStringValue()
	}
	identity := revisionVectorIdentity{
		documentID: domain.DocumentID(equal("doc_id")), revision: equal(domain.VectorRevisionKey), attempt: equal(domain.VectorAttemptKey),
	}
	if identity.revision == "" {
		v.unqualifiedDeletes++
	}
	return v.delayDelete(ctx, identity, func() error { return v.MemoryIndex.DeleteVectorsByFilter(ctx, filter) })
}

func (v *delayedRevisionVectors) delayDelete(ctx context.Context, identity revisionVectorIdentity, apply func() error) error {
	if v.operation == upsert {
		return apply()
	}
	return v.delay(ctx, delayedVectorCall{operation: v.operation, identity: identity}, apply)
}

// idVectorIdentity reads the target from an ID of the form document/incarnation/attempt/chunk.
func idVectorIdentity(id string) revisionVectorIdentity {
	parts := strings.Split(id, "/")
	if len(parts) != 4 {
		return revisionVectorIdentity{}
	}
	return revisionVectorIdentity{documentID: domain.DocumentID(parts[0]), revision: parts[1], attempt: parts[2]}
}
