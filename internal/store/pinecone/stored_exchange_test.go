package pinecone

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

// lateIndex shows only the first records of each upsert to a query until the rest is released.
type lateIndex struct {
	*MemoryIndex
	hidden  map[string]bool
	queries []*pinecone.QueryByVectorValuesRequest
}

func (i *lateIndex) QueryByVectorValues(ctx context.Context, req *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
	i.queries = append(i.queries, req)
	res, err := i.MemoryIndex.QueryByVectorValues(ctx, req)
	if err != nil {
		return nil, err
	}
	kept := res.Matches[:0]
	for _, match := range res.Matches {
		if !i.hidden[match.Vector.Id] {
			kept = append(kept, match)
		}
	}
	res.Matches = kept
	return res, nil
}

func revisionChunks(doc domain.DocumentID, revision string, count int) []domain.Chunk {
	chunks := attemptChunks(doc, "", "", count)
	for i := range chunks {
		chunks[i].Metadata = nil
		chunks[i].RevisionID, chunks[i].VectorID = revision, domain.FormatRevisionVectorID(doc, revision, i)
	}
	return chunks
}

func TestFindableVectorsCountsOneAttemptOrRevision(t *testing.T) {
	all := ownershipFilters{document: true, revision: true, attempt: true}
	for _, tt := range []struct {
		name     string
		filters  ownershipFilters
		manifest bool
		topK     uint32
	}{
		{name: "tagged", filters: all, topK: 30},
		{name: "tagged, attempts are not indexed", filters: ownershipFilters{document: true, revision: true}, topK: MaxVisibleVectors},
		{name: "tagged, only documents are indexed", filters: ownershipFilters{document: true}, topK: MaxVisibleVectors},
		{name: "manifest", filters: all, manifest: true, topK: 30},
	} {
		t.Run(tt.name, func(t *testing.T) {
			index := &lateIndex{MemoryIndex: NewMemoryIndex(2), hidden: map[string]bool{}}
			_, client := newAttemptIndex(false)
			client.defaultConn, client.ownershipFilters = index, tt.filters
			earlier, written := attemptChunks("doc", "rev", "first", 40), attemptChunks("doc", "rev", "second", 30)
			if tt.manifest {
				earlier, written = revisionChunks("doc", "first", 40), revisionChunks("doc", "second", 30)
			}
			require.NoError(t, client.Upsert(t.Context(), "", earlier))
			found, err := client.FindableVectors(t.Context(), written)
			require.NoError(t, err)
			require.Zero(t, found, "the earlier vectors of the document do not count")

			require.NoError(t, client.Upsert(t.Context(), "", written))
			for _, id := range index.IDs()[60:] {
				index.hidden[id] = true
			}
			found, err = client.FindableVectors(t.Context(), written)
			require.NoError(t, err)
			require.Equal(t, 20, found, "a part of the vectors is not taken for all")
			clear(index.hidden)
			found, err = client.FindableVectors(t.Context(), written)
			require.NoError(t, err)
			require.Equal(t, len(written), found)
			require.Len(t, index.queries, 3, "one request for each look")
			for _, query := range index.queries {
				require.Equal(t, tt.topK, query.TopK)
				require.False(t, query.IncludeMetadata || query.IncludeValues, "so many matches fit only without their content")
			}
		})
	}
}

func TestFindableVectorsRefusesAPart(t *testing.T) {
	index := &lateIndex{MemoryIndex: NewMemoryIndex(2)}
	_, client := newAttemptIndex(false)
	client.defaultConn = index
	_, err := client.FindableVectors(t.Context(), attemptChunks("doc", "rev", "first", MaxVisibleVectors+1))
	require.ErrorIs(t, err, ErrTooManyVectors)
	require.Empty(t, index.queries)

	// Without an index on the attempt, the vectors of the earlier one fill the answer.
	client.ownershipFilters = ownershipFilters{document: true}
	earlier, written := attemptChunks("doc", "rev", "first", MaxVisibleVectors), attemptChunks("doc", "rev", "second", 5)
	for i := range earlier {
		earlier[i].Embedding = written[0].Embedding
	}
	require.NoError(t, client.Upsert(t.Context(), "", append(earlier, written...)))
	_, err = client.FindableVectors(t.Context(), written)
	require.ErrorIs(t, err, ErrTooManyVectors)

	client.ownershipFilters = ownershipFilters{}
	_, err = client.FindableVectors(t.Context(), written)
	require.ErrorContains(t, err, "indexed doc_id")
	found, err := client.FindableVectors(t.Context(), nil)
	require.NoError(t, err)
	require.Zero(t, found)
}

// TestCanShowAll asks before the embeddings what TestFindableVectorsRefusesAPart shows after them.
func TestCanShowAll(t *testing.T) {
	tagged, manifest := attemptChunks("doc", "rev", "second", 6000), revisionChunks("doc", "second", 6000)
	for _, tt := range []struct {
		name    string
		filters ownershipFilters
		chunks  []domain.Chunk
		earlier int
		want    bool
	}{
		{"above the limit alone", ownershipFilters{document: true, revision: true, attempt: true}, make([]domain.Chunk, MaxVisibleVectors+1), 0, false},
		{"both cuts fit", ownershipFilters{document: true}, tagged, MaxVisibleVectors - 6000, true},
		{"attempts are not indexed", ownershipFilters{document: true, revision: true}, tagged, MaxVisibleVectors - 5999, false},
		{"attempts are indexed", ownershipFilters{document: true, revision: true, attempt: true}, tagged, 6000, true},
		{"manifest", ownershipFilters{document: true}, manifest, 6000, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, client := newAttemptIndex(false)
			client.ownershipFilters = tt.filters
			shown, err := client.CanShowAll(t.Context(), tt.chunks, tt.earlier)
			require.NoError(t, err)
			require.Equal(t, tt.want, shown)
		})
	}
}

func TestDeleteOtherAttemptsKeepsOne(t *testing.T) {
	eachLookup(t, func(t *testing.T, withoutListing bool) {
		index, client := newAttemptIndex(withoutListing)
		for _, attempt := range []string{"first", "kept", "kept-not", "third"} {
			require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev", attempt, 150)))
		}
		require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc", "rev2", "first", 3)))
		require.NoError(t, client.Upsert(t.Context(), "", attemptChunks("doc2", "rev", "first", 3)))
		require.NoError(t, client.DeleteOtherAttempts(t.Context(), "doc", "rev", "kept"))
		require.Equal(t, 150+3+3, index.Len())
		require.Len(t, attemptIDs(index, "kept"), 150)
		require.Zero(t, index.filterDeletes, "a late filter delete could match a later attempt")
		deletes := index.deletes
		require.NoError(t, client.DeleteOtherAttempts(t.Context(), "doc", "rev", "kept"))
		require.Equal(t, deletes, index.deletes, "nothing is left to delete")
		for _, keep := range []string{"", "a/b"} {
			require.ErrorContains(t, client.DeleteOtherAttempts(t.Context(), "doc", "rev", keep), "invalid vector attempt target")
		}
		require.Equal(t, 156, index.Len())
	})
}

// TestGuardedUpsertsAreJournaled writes inside a writer operation, which has to account for every request.
func TestGuardedUpsertsAreJournaled(t *testing.T) {
	t.Run("HTTP data plane", func(t *testing.T) {
		c, server := writerDeleteClient(t, func(w http.ResponseWriter, n int, _ writerDeleteRequest) {
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("x-pinecone-request-lsn", fmt.Sprint(40+n))
			_, _ = io.WriteString(w, `{"upsertedCount":1}`)
		})
		var records []writerAttemptRecord
		probe, err := c.UpsertWithVisibility(recordWriterAttempts(t.Context(), &records), "", testChunks(2, 2, 10))
		require.NoError(t, err)
		require.NotNil(t, probe)
		require.Equal(t, 3, server.count())
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterAcknowledged, domain.ExternalWriterRejected, domain.ExternalWriterAcknowledged}, outcomesOf(records))
		require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 42, HasLSN: true}, records[2].Reply)
		require.Equal(t, domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: defaultNamespace}, records[0].Target)
	})
	t.Run("without the data plane", func(t *testing.T) {
		index, client := newAttemptIndex(false)
		var records []writerAttemptRecord
		require.NoError(t, client.Upsert(recordWriterAttempts(t.Context(), &records), "", attemptChunks("doc", "rev", "first", 150)))
		require.Equal(t, 150, index.Len())
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterAcknowledged, domain.ExternalWriterAcknowledged}, outcomesOf(records))
		require.False(t, records[0].Reply.HasLSN)
	})
}
