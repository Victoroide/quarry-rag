package pinecone

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// manifestQueryClient deletes the vectors of a revision only through queries.
func manifestQueryClient(query func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error), deleteIDs func(context.Context, []string) error) *Client {
	conn := &fakeIndexConn{
		filterDelete: func(context.Context, *structpb.Struct) error {
			return status.Error(codes.Unimplemented, "filter deletion unavailable")
		},
		list: func(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
			return nil, status.Error(codes.Unimplemented, "listing unsupported")
		},
		query: query, deleteIDs: deleteIDs,
	}
	return testClient(conn)
}

func revisionMatch(i int) *pinecone.ScoredVector {
	return &pinecone.ScoredVector{Vector: &pinecone.Vector{Id: fmt.Sprint("doc-1#rev-1#", i), Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
		"doc_id": structpb.NewStringValue("doc-1"), "revision_id": structpb.NewStringValue("rev-1"),
	}}}}
}

func TestDeleteByManifestQueryReportsVectorsBehindDeletedOnes(t *testing.T) {
	const total = cleanupPageSize + 1
	visible := make(map[string]bool, total)
	for i := range total {
		visible[revisionMatch(i).Vector.Id] = true
	}
	stale := true
	client := manifestQueryClient(func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
		var page pinecone.QueryVectorsResponse
		for i := range total {
			// A stale index still returns the deleted vectors, and they fill the page.
			if match := revisionMatch(i); len(page.Matches) < cleanupPageSize && (stale || visible[match.Vector.Id]) {
				page.Matches = append(page.Matches, match)
			}
		}
		return &page, nil
	}, func(_ context.Context, ids []string) error {
		for _, id := range ids {
			delete(visible, id)
		}
		return nil
	})
	require.ErrorContains(t, client.DeleteByManifestRevision(t.Context(), "doc-1", "rev-1", nil), "other vectors can remain")
	require.Equal(t, map[string]bool{revisionMatch(cleanupPageSize).Vector.Id: true}, visible)
	stale = false
	require.NoError(t, client.DeleteByManifestRevision(t.Context(), "doc-1", "rev-1", nil))
	require.Empty(t, visible)
}

func TestDeleteByManifestQueryEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		next := 0
		client := manifestQueryClient(func(ctx context.Context, _ *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			if next > 100*cleanupPageSize {
				return &pinecone.QueryVectorsResponse{}, nil
			}
			var page pinecone.QueryVectorsResponse
			for range cleanupPageSize {
				page.Matches = append(page.Matches, revisionMatch(next))
				next++
			}
			return &page, nil
		}, func(context.Context, []string) error { return nil })
		start := time.Now()
		require.ErrorIs(t, client.DeleteByManifestRevision(t.Context(), "doc-1", "rev-1", nil), context.DeadlineExceeded)
		require.LessOrEqual(t, time.Since(start), client.timeout)
	})
}
