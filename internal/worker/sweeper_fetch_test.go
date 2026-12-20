package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/Victoroide/quarry-rag/internal/testutil/pineconetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// hostedPresenceChecker deletes through the fake and checks presence through
// the store client over gRPC, so presence replies are sized as in production.
type hostedPresenceChecker struct {
	*fakePresenceVectors
	client *pcstore.Client
}

func (c hostedPresenceChecker) FetchPresentVectorIDs(ctx context.Context, namespace string, ids []string) ([]string, error) {
	return c.client.FetchPresentVectorIDs(ctx, namespace, ids)
}

func TestSweeperRepairsResidueBehindOversizedFetch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ids, page int
		dims      int
		textBytes int
	}{
		{name: "default page at 3072 dimensions", ids: 100, page: 100, dims: 3072, textBytes: 30000},
		{name: "largest page at 1024 dimensions", ids: 1000, page: 1000, dims: 1024, textBytes: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const doc, rev = "doc-a", "rev-a"
			task := domain.VectorCleanupTask{RevisionID: rev, DocumentID: doc, State: "pending"}
			vecs := &fakePresenceVectors{present: map[string]bool{}, reappear: map[string]int{}}
			values := make([]float32, tc.dims)
			records := make(map[string]pineconetest.FetchRecord, tc.ids)
			for i := range tc.ids {
				id := fmt.Sprintf("%s#%s#%d", doc, rev, i)
				task.VectorIDs = append(task.VectorIDs, id)
				vecs.present[id] = true
				// The first delete of every vector does not take effect.
				vecs.reappear[id] = 1
				md, err := structpb.NewStruct(map[string]any{"doc_id": doc, "revision_id": rev, "chunk_index": float64(i), "text": strings.Repeat("t", tc.textBytes)})
				require.NoError(t, err)
				records[id] = pineconetest.FetchRecord{Values: values, Metadata: md}
			}
			server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
				vecs.mu.Lock()
				defer vecs.mu.Unlock()
				record, ok := records[id]
				return record, ok && vecs.present[id]
			})
			client := pcstore.NewClientForIndex(server.Connection(t), &config.Config{
				PineconeMaxAttempts: 5, PineconeTimeout: 10 * time.Second, EmbeddingDimensions: tc.dims, PineconeUpsertBatchSize: 100,
			}, "local")
			store := newFakeManifestStore(task)
			sweeper := NewSweeper(store, hostedPresenceChecker{vecs, client}, SweepOptions{
				Owner: "sweep-fetch", PageSize: tc.page, Budget: 100000,
				ConvergenceDelay: time.Hour, RetryBaseDelay: time.Hour, RetryMaxDelay: time.Hour,
			})
			ids := task.VectorIDs
			requestsSince := func(before int) [][]string {
				var out [][]string
				for _, request := range server.Requests()[before:] {
					out = append(out, request.IDs)
				}
				return out
			}

			// Pass 1 deletes every vector, but the deletes are lost.
			rep, err := sweeper.SweepOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, rep.TasksDeferred)
			require.Equal(t, "verifying", store.tasks[rev].State)
			require.Empty(t, server.Requests())

			// Pass 2 reads the residue in halves and deletes all of it again.
			store.makeDue(rev)
			rep, err = sweeper.SweepOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, [][]string{ids, ids[:tc.ids/2], ids[tc.ids/2:]}, requestsSince(0))
			require.Equal(t, 1, rep.TasksUnresolved)
			require.Equal(t, tc.ids, rep.UnresolvedVectors)
			require.Equal(t, fmt.Sprintf("unresolved residue: %d vector(s) still present for revision %s", tc.ids, rev), rep.LastError)
			require.Equal(t, "unresolved", store.tasks[rev].State)
			require.Equal(t, [][]string{ids, ids}, vecs.deletedCalls)
			require.Empty(t, vecs.present)

			// Pass 3 finds nothing and waits one more convergence check.
			store.makeDue(rev)
			rep, err = sweeper.SweepOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, rep.TasksDeferred)
			require.Equal(t, "verifying", store.tasks[rev].State)
			require.Equal(t, [][]string{ids}, requestsSince(3))

			// Pass 4 completes the cleanup.
			store.makeDue(rev)
			rep, err = sweeper.SweepOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, rep.TasksCompleted)
			require.Empty(t, store.tasks)
			require.Equal(t, [][]string{ids}, requestsSince(4))
		})
	}
}
