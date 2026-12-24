package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

// storedID returns an ID as the chunker writes it and the stores keep it: 32 hexadecimal digits, here with a name in them.
func storedID(name string) domain.ChunkID {
	id := fmt.Sprintf("%x", name)
	return domain.ChunkID(strings.Repeat("0", 32-len(id)) + id)
}

// foundByWords finds a chunk that is far from every question, and then the ones in also.
type foundByWords struct {
	asked []domain.WordQuery
	also  []domain.ScoredChunk
}

func (w *foundByWords) QueryWords(_ context.Context, query domain.WordQuery) ([]domain.ScoredChunk, domain.WordSearchStatus, error) {
	w.asked = append(w.asked, query)
	code := domain.ScoredChunk{Chunk: domain.Chunk{ID: storedID("code"), DocumentID: "codes", Text: "Part KX-200", Metadata: map[string]any{}}, Score: 0.1}
	if query.Document != "" && query.Document != "codes" {
		return nil, domain.WordSearchOK, nil
	}
	return append([]domain.ScoredChunk{code}, w.also...), domain.WordSearchOK, nil
}

// TestAChunkThatOnlyItsWordsFindReachesTheAnswer runs both routing policies and all modes that
// search the whole scope.
func TestAChunkThatOnlyItsWordsFindReachesTheAnswer(t *testing.T) {
	vs := memory.NewFakeVectorStore()
	var chunks []domain.Chunk
	for i := range 30 {
		chunks = append(chunks, domain.Chunk{ID: storedID(fmt.Sprintf("near-%02d", i)), DocumentID: domain.DocumentID(fmt.Sprintf("d%d", i%3)), Text: "A valve", Embedding: []float32{1, float32(i) / 100}})
	}
	require.NoError(t, vs.Upsert(t.Context(), "", chunks))
	for _, policy := range []retriever.RoutingPolicy{retriever.RoutingPolicyLegacy, retriever.RoutingPolicyEvidence} {
		for _, mode := range []string{"auto", "global"} {
			t.Run(string(policy)+"/"+mode, func(t *testing.T) {
				words := &foundByWords{}
				ret := retriever.NewRetriever(vs, &scopeCountingEmbedder{}, 0.7, 5, retriever.WithWordSearch(words))
				qc := &QueryContext{OriginalQuery: "KX-200", SubQueries: []string{"KX-200", "valve"}, RequestedMode: mode}
				routing := NewRoutingStageWithConfig(ret, nil, nil, RoutingConfig{Policy: policy, Margin: 0.08, Calibrated: true})
				require.NoError(t, routing.Run(t.Context(), qc))
				require.Empty(t, words.asked, "the vectors alone choose the route")
				if policy == retriever.RoutingPolicyEvidence && mode == "auto" {
					require.Len(t, qc.scopedSearch, 30, "all 30 chunks, because 50 are asked for")
				}
				require.NoError(t, NewRetrievalStage(ret).Run(t.Context(), qc))
				require.Len(t, words.asked, 1)
				require.Equal(t, "KX-200", words.asked[0].Question)
				require.Len(t, qc.RetrievedChunks, 5)
				require.Equal(t, storedID("code"), qc.RetrievedChunks[1].Chunk.ID, "it shares the first place of the vectors")
				require.Equal(t, []string{"words"}, qc.RetrievedChunks[1].MatchedBy)
				require.InDelta(t, 1, qc.TopScore, 1e-6, "the best similarity")
			})
		}
	}
}

// TestAChunkThatBothSearchesFindIsOneHit finds the fourth chunk of the vectors by its words too. With the sum of both
// places it comes first, takes one place, and has the same ID under every route.
func TestAChunkThatBothSearchesFindIsOneHit(t *testing.T) {
	vs := memory.NewFakeVectorStore()
	var chunks []domain.Chunk
	for i := range 30 {
		chunks = append(chunks, domain.Chunk{ID: storedID(fmt.Sprintf("near-%02d", i)), DocumentID: domain.DocumentID(fmt.Sprintf("d%d", i%3)), Text: "A valve", Embedding: []float32{1, float32(i) / 100}})
	}
	require.NoError(t, vs.Upsert(t.Context(), "", chunks))
	for _, policy := range []retriever.RoutingPolicy{retriever.RoutingPolicyLegacy, retriever.RoutingPolicyEvidence} {
		for _, mode := range []string{"auto", "global"} {
			t.Run(string(policy)+"/"+mode, func(t *testing.T) {
				ret := retriever.NewRetriever(vs, &scopeCountingEmbedder{}, 0.7, 5, retriever.WithWordSearch(&foundByWords{also: []domain.ScoredChunk{{Chunk: chunks[3]}}}))
				qc := &QueryContext{OriginalQuery: "KX-200", SubQueries: []string{"KX-200", "valve"}, RequestedMode: mode}
				require.NoError(t, NewRoutingStageWithConfig(ret, nil, nil, RoutingConfig{Policy: policy, Margin: 0.08, Calibrated: true}).Run(t.Context(), qc))
				require.NoError(t, NewRetrievalStage(ret).Run(t.Context(), qc))
				var ids []domain.ChunkID
				for _, hit := range qc.RetrievedChunks {
					ids = append(ids, hit.Chunk.ID)
				}
				require.Equal(t, []domain.ChunkID{storedID("near-03"), storedID("near-00"), storedID("code"), storedID("near-01"), storedID("near-02")}, ids)
				require.Equal(t, []string{"vector", "words"}, qc.RetrievedChunks[0].MatchedBy)
			})
		}
	}
}

// requireDistinct fails if a chunk takes two places, also under two spellings of its ID.
func requireDistinct(t *testing.T, hits []domain.ScoredChunk) {
	t.Helper()
	seen := map[string]bool{}
	for _, hit := range hits {
		id := strings.ToLower(strings.ReplaceAll(string(hit.Chunk.ID), "-", ""))
		require.False(t, seen[id], "chunk %s is there twice", id)
		seen[id] = true
	}
}

// TestWordsFillUpAShortRoutedDocument routes to a document with one chunk. The code stands in
// another one, whose vector is far. The search for words also finds one of the far chunks.
func TestWordsFillUpAShortRoutedDocument(t *testing.T) {
	vs := memory.NewFakeVectorStore()
	chunks := []domain.Chunk{{ID: storedID("short"), DocumentID: "short", Text: "A valve", Embedding: []float32{1, 0}}}
	for i := range 6 {
		chunks = append(chunks, domain.Chunk{ID: storedID(fmt.Sprintf("far-%d", i)), DocumentID: domain.DocumentID(fmt.Sprintf("d%d", i)), Text: "A pump", Embedding: []float32{0.3, 1}})
	}
	require.NoError(t, vs.Upsert(t.Context(), "", chunks))
	for _, policy := range []retriever.RoutingPolicy{retriever.RoutingPolicyLegacy, retriever.RoutingPolicyEvidence} {
		ret := retriever.NewRetriever(vs, &scopeCountingEmbedder{}, 0.7, 5, retriever.WithWordSearch(&foundByWords{also: []domain.ScoredChunk{{Chunk: chunks[4]}}}))
		qc := &QueryContext{OriginalQuery: "KX-200", SubQueries: []string{"KX-200"}, RequestedMode: "auto"}
		require.NoError(t, NewRoutingStageWithConfig(ret, nil, nil, RoutingConfig{Policy: policy, Margin: 0.08, Calibrated: true}).Run(t.Context(), qc))
		require.NoError(t, NewRetrievalStage(ret).Run(t.Context(), qc))
		require.Equal(t, "LOCAL", qc.RetrievalMode, policy)
		require.Len(t, qc.RetrievedChunks, 5, policy)
		require.Equal(t, storedID("short"), qc.RetrievedChunks[0].Chunk.ID, "the routed document comes first")
		require.Equal(t, storedID("far-3"), qc.RetrievedChunks[1].Chunk.ID, "%s: both searches found it", policy)
		require.Equal(t, []string{"vector", "words"}, qc.RetrievedChunks[1].MatchedBy, policy)
		require.Equal(t, storedID("code"), qc.RetrievedChunks[2].Chunk.ID, policy)
		requireDistinct(t, qc.RetrievedChunks)
		for _, hit := range qc.RetrievedChunks {
			require.NotEmpty(t, hit.MatchedBy, "%s: %s", policy, hit.Chunk.ID)
		}
	}
}

// TestDiverseContextFollowsJoinedPlaces has a chunk that its words bring to the second place,
// although its similarity is the lowest.
func TestDiverseContextFollowsJoinedPlaces(t *testing.T) {
	hit := func(id, text string, score, joined float64) domain.ScoredChunk {
		return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(id), Text: text}, Score: score, Joined: joined}
	}
	first, code, far := "The pump runs at night.", "Part KX-200 seals the valve.", "Orders arrive on Monday."
	for _, test := range []struct {
		joined bool
		want   domain.ChunkID
	}{{true, "code"}, {false, "far"}} {
		usable := []domain.ScoredChunk{hit("first", first, 0.9, 0), hit("code", code, 0.6, 0), hit("far", far, 0.8, 0)}
		if test.joined {
			for i := range usable {
				usable[i].Joined = 1 / float64(61+i)
			}
		}
		out, _, err := selectDiverseChunks(t.Context(), usable, []string{first, code, far}, 100, 0.9, 0.5, 2, 1<<20)
		require.NoError(t, err)
		require.Len(t, out, 2)
		require.Equal(t, test.want, out[1].Chunk.ID, "joined %v", test.joined)
	}
}
