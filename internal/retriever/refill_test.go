package retriever

import (
	"context"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// refillRankedStore adds the hosted refill surface to rankedStore.
type refillRankedStore struct{ *rankedStore }

func (refillRankedStore) VisibilityRefillLimit() int { return 5 }

func (s refillRankedStore) QueryCandidates(_ context.Context, _ []float32, k int, f domain.VectorFilter) ([]domain.ScoredChunk, error) {
	return s.rank("candidates", k, f), nil
}

func (s refillRankedStore) QueryFilteredBudgeted(_ context.Context, _ []float32, k int, f domain.VectorFilter, budget int) ([]domain.ScoredChunk, int, error) {
	if budget < 1 {
		return nil, 0, domain.ErrVectorQueryBudget
	}
	return s.rank("budgeted", k, f), 1, nil
}

func hideChunks(hidden ...string) func(context.Context, []domain.ScoredChunk, domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	return func(_ context.Context, in []domain.ScoredChunk, _ domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
		var out []domain.ScoredChunk
		for _, sc := range in {
			hide := false
			for _, id := range hidden {
				hide = hide || string(sc.Chunk.ID) == id
			}
			if !hide {
				out = append(out, sc)
			}
		}
		return out, len(out) < len(in), nil
	}
}

func TestVisibleLocalSmallLimitKeepsRoutedDocument(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			store := &rankedStore{corpus: issueCorpus()}
			result, err := NewRetriever(refillRankedStore{store}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", limit, domain.VectorFilter{}, 1, hideChunks())
			require.NoError(t, err)
			require.Equal(t, RetrievalModeLocal, result.Mode)
			require.Equal(t, []string{"contract-0", "contract-1"}[:limit], chunkIDs(result.Chunks))
			require.Equal(t, []string{fmt.Sprintf("candidates k=%d docs=[contract]", limit)}, store.calls)
		})
	}
}

func TestVisibleLocalSmallLimitRemovalUsesAllowance(t *testing.T) {
	for _, tc := range []struct {
		budget int
		want   []string
		calls  []string
	}{
		{0, []string{"contract-1"}, []string{"candidates k=2 docs=[contract]"}},
		{1, []string{"contract-1", "contract-2"}, []string{"candidates k=2 docs=[contract]", "budgeted k=4 docs=[contract]"}},
	} {
		t.Run(fmt.Sprintf("budget=%d", tc.budget), func(t *testing.T) {
			store := &rankedStore{corpus: issueCorpus()}
			result, err := NewRetriever(refillRankedStore{store}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 2, domain.VectorFilter{}, tc.budget, hideChunks("contract-0"))
			require.NoError(t, err)
			require.Equal(t, tc.want, chunkIDs(result.Chunks))
			require.Equal(t, tc.calls, store.calls)
		})
	}
}

func TestVisibleLocalSparseSmallLimitRunsBaselineTopUp(t *testing.T) {
	store := &rankedStore{corpus: []domain.ScoredChunk{scored("manual", 0, .80), scored("manual", 1, .79), scored("contract", 0, .70)}}
	result, err := NewRetriever(refillRankedStore{store}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 2, domain.VectorFilter{}, 0, hideChunks())
	require.NoError(t, err)
	require.Equal(t, []string{"contract-0", "manual-0"}, chunkIDs(result.Chunks))
	require.Equal(t, []string{"candidates k=2 docs=[contract]", "candidates k=2 docs=[]"}, store.calls)
}

func TestVisibleLocalSparseRoutedChunksComeFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden []string
		budget int
		want   []string
		calls  []string
	}{
		{"mandatory top-up", nil, 0, []string{"contract-0", "manual-0", "manual-1", "manual-2"},
			[]string{"candidates k=4 docs=[contract]", "candidates k=4 docs=[]"}},
		{"wider search finds no routed chunk", []string{"contract-0"}, 1, []string{"manual-0", "manual-1", "manual-2"},
			[]string{"candidates k=4 docs=[contract]", "budgeted k=5 docs=[contract]", "candidates k=5 docs=[]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &rankedStore{corpus: []domain.ScoredChunk{scored("manual", 0, .80), scored("manual", 1, .79), scored("manual", 2, .78), scored("contract", 0, .70)}}
			result, err := NewRetriever(refillRankedStore{store}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{}, tc.budget, hideChunks(tc.hidden...))
			require.NoError(t, err)
			require.Equal(t, tc.want, chunkIDs(result.Chunks))
			require.Equal(t, tc.calls, store.calls)
		})
	}
	// A top-up that the visibility check caused also keeps the routed chunks first.
	store := &rankedStore{corpus: issueCorpus()}
	result, err := NewRetriever(refillRankedStore{store}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{}, 2, hideChunks("contract-0", "contract-1"))
	require.NoError(t, err)
	require.Equal(t, []string{"contract-2", "contract-3", "manual-0", "manual-1"}, chunkIDs(result.Chunks))
}

// wideRefillStore allows larger hosted responses than refillRankedStore.
type wideRefillStore struct{ refillRankedStore }

func (wideRefillStore) VisibilityRefillLimit() int { return 90 }

// outdatedContract ranks the first chunks of the routed document, which the
// visibility check removes, above four visible chunks of another document.
func outdatedContract(outdated int) (corpus []domain.ScoredChunk, hidden []string) {
	for i := range outdated {
		sc := scored("contract", i, .99-float64(i)/100)
		corpus, hidden = append(corpus, sc), append(hidden, string(sc.Chunk.ID))
	}
	for i := range 4 {
		corpus = append(corpus, scored("manual", i, .50-float64(i)/100))
	}
	return corpus, hidden
}

func TestVisibleLocalTopUpLooksPastRemovedChunks(t *testing.T) {
	manual := []string{"manual-0", "manual-1", "manual-2", "manual-3"}
	for _, tc := range []struct {
		name     string
		outdated int
		capped   bool
		budget   int
		want     []string
		calls    []string
	}{
		{"no allowance left for the top-up", 4, false, 1, nil,
			[]string{"candidates k=4 docs=[contract]", "budgeted k=8 docs=[contract]"}},
		{"optional top-up", 4, false, 2, manual,
			[]string{"candidates k=4 docs=[contract]", "budgeted k=8 docs=[contract]", "budgeted k=8 docs=[]"}},
		{"wider search removes more", 8, false, 2, manual,
			[]string{"candidates k=4 docs=[contract]", "budgeted k=8 docs=[contract]", "budgeted k=12 docs=[]"}},
		{"mandatory top-up without allowance", 2, false, 0, manual,
			[]string{"candidates k=4 docs=[contract]", "candidates k=6 docs=[]"}},
		{"response limit", 4, true, 2, manual[:1],
			[]string{"candidates k=4 docs=[contract]", "budgeted k=5 docs=[contract]", "budgeted k=5 docs=[]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			corpus, hidden := outdatedContract(tc.outdated)
			store := &rankedStore{corpus: corpus}
			var hosted domain.VectorStore = wideRefillStore{refillRankedStore{store}}
			if tc.capped {
				hosted = refillRankedStore{store}
			}
			result, err := NewRetriever(hosted, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{}, tc.budget, hideChunks(hidden...))
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, chunkIDs(result.Chunks))
			require.Equal(t, tc.calls, store.calls)
		})
	}
}

// One logical chunk can have a hit for each outdated revision of its document.
func TestVisibleLocalTopUpCountsEveryRemovedRevision(t *testing.T) {
	hide := func(_ context.Context, in []domain.ScoredChunk, _ domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
		var out []domain.ScoredChunk
		for _, sc := range in {
			if sc.Chunk.DocumentID != "contract" {
				out = append(out, sc)
			}
		}
		return out, len(out) < len(in), nil
	}
	for _, tc := range []struct {
		name     string
		outdated int
		budget   int
	}{
		{"mandatory top-up", 2, 0},
		{"optional top-up", 4, 2},
	} {
		for _, kind := range []string{"manifest", "attempt"} {
			t.Run(tc.name+" after a new "+kind, func(t *testing.T) {
				var corpus []domain.ScoredChunk
				for i := range tc.outdated {
					sc := scored("contract", i/2, .99-float64(i)/100)
					revision := []string{"r1", "r2"}[i%2]
					if kind == "manifest" {
						sc.Chunk.RevisionID = revision
					} else {
						sc.Chunk.Metadata = map[string]any{domain.VectorRevisionKey: "incarnation", domain.VectorAttemptKey: revision}
					}
					corpus = append(corpus, sc)
				}
				manual, _ := outdatedContract(0)
				store := &rankedStore{corpus: append(corpus, manual...)}
				result, err := NewRetriever(wideRefillStore{refillRankedStore{store}}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{}, tc.budget, hide)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{"manual-0", "manual-1", "manual-2", "manual-3"}, chunkIDs(result.Chunks))
			})
		}
	}
}

func TestVisibleLocalTopUpKeepsResponseLimitBelowTopK(t *testing.T) {
	corpus, hidden := outdatedContract(4)
	store := &rankedStore{corpus: corpus}
	_, err := NewRetriever(refillRankedStore{store}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 7, domain.VectorFilter{}, 2, hideChunks(hidden...))
	require.NoError(t, err)
	require.Greater(t, len(store.calls), 1)
	for _, call := range store.calls[1:] {
		require.Contains(t, call, " k=5 ")
	}
}

func TestVisibleLocalTopUpSkipsRepeatedSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed []string
		hidden  []string
		budget  int
		want    []string
		calls   []string
	}{
		{"only the routed document", []string{"contract"}, nil, 0, []string{"contract-0", "contract-1"},
			[]string{"candidates k=4 docs=[contract]"}},
		{"another document allowed", []string{"contract", "manual"}, nil, 0, []string{"contract-0", "contract-1", "manual-0"},
			[]string{"candidates k=4 docs=[contract]", "candidates k=4 docs=[contract manual]"}},
		{"removed chunk without allowance", []string{"contract"}, []string{"contract-0"}, 0, []string{"contract-1"},
			[]string{"candidates k=4 docs=[contract]", "candidates k=5 docs=[contract]"}},
		{"wider search already covered the scope", []string{"contract"}, []string{"contract-0"}, 1, []string{"contract-1"},
			[]string{"candidates k=4 docs=[contract]", "budgeted k=8 docs=[contract]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &rankedStore{corpus: []domain.ScoredChunk{scored("manual", 0, .80), scored("contract", 0, .70), scored("contract", 1, .60)}}
			result, err := NewRetriever(wideRefillStore{refillRankedStore{store}}, nil, .7, 10).RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{DocumentIDs: tc.allowed}, tc.budget, hideChunks(tc.hidden...))
			require.NoError(t, err)
			require.Equal(t, RetrievalModeLocal, result.Mode)
			require.Equal(t, tc.want, chunkIDs(result.Chunks))
			require.Equal(t, tc.calls, store.calls)
		})
	}
}
