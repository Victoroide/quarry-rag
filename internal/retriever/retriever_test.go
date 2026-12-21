package retriever

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

type localScopedStore struct {
	*memory.FakeVectorStore
	filters []domain.VectorFilter
}

func (s *localScopedStore) QueryFiltered(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.filters = append(s.filters, filter)
	return s.FakeVectorStore.QueryFiltered(ctx, embedding, topK, filter)
}

func TestLocalRetrievalStaysWithinAllowlist(t *testing.T) {
	for _, tt := range []struct {
		name, target string
		allowed      []string
		calls        int
	}{
		{name: "authorized target", target: "allowed", allowed: []string{"allowed", "other"}, calls: 2},
		{name: "unauthorized target", target: "private", allowed: []string{"allowed", "other"}, calls: 1},
		{name: "empty allowlist", target: "private", allowed: []string{}, calls: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &localScopedStore{FakeVectorStore: memory.NewFakeVectorStore()}
			require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{
				{ID: "allowed", DocumentID: "allowed", Embedding: []float32{.8, .6}, Metadata: map[string]any{"doc_type": "report"}},
				{ID: "other", DocumentID: "other", Embedding: []float32{.9, .1}, Metadata: map[string]any{"doc_type": "report"}},
				{ID: "private", DocumentID: "private", Embedding: []float32{1, 0}, Metadata: map[string]any{"doc_type": "report"}},
				{ID: "wrong-type", DocumentID: "allowed", Embedding: []float32{1, 0}, Metadata: map[string]any{"doc_type": "note"}},
			}))
			filter := domain.VectorFilter{DocType: "report", DocumentIDs: tt.allowed}
			result, err := NewRetriever(store, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeLocal, tt.target, 10, filter)
			require.NoError(t, err)
			require.Len(t, store.filters, tt.calls)
			if tt.calls == 0 {
				require.Empty(t, result.Chunks)
				return
			}
			require.Len(t, result.Chunks, 2)
			for _, sc := range result.Chunks {
				require.Contains(t, tt.allowed, string(sc.Chunk.DocumentID))
				require.Equal(t, "report", sc.Chunk.Metadata["doc_type"])
			}
			require.Equal(t, filter, store.filters[len(store.filters)-1])
			require.Equal(t, []string{"allowed", "other"}, tt.allowed)
		})
	}
}

type localSequenceStore struct {
	domain.VectorStore
	results [][]domain.ScoredChunk
	filters []domain.VectorFilter
	err     error
}

func (s *localSequenceStore) QueryFiltered(_ context.Context, _ []float32, _ int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.filters = append(s.filters, filter)
	if len(s.filters) == 2 && s.err != nil {
		return nil, s.err
	}
	return s.results[len(s.filters)-1], nil
}

func TestLocalTopUpSortsDeduplicatesAndTrims(t *testing.T) {
	chunk := func(id string, score float64) domain.ScoredChunk {
		return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(id)}, Score: score}
	}
	store := &localSequenceStore{results: [][]domain.ScoredChunk{
		{chunk("local", .6)},
		{chunk("last", .3), chunk("local", .8), chunk("first", 1), chunk("second", .9)},
	}}
	result, err := NewRetriever(store, nil, .7, 3).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeLocal, "target", 0, domain.VectorFilter{})
	require.NoError(t, err)
	require.Len(t, result.Chunks, 3)
	require.Equal(t, []domain.ScoredChunk{chunk("first", 1), chunk("second", .9), chunk("local", .8)}, result.Chunks)
	require.Equal(t, 1.0, result.TopScore)
	require.Equal(t, RetrievalModeLocal, result.Mode)
}

func TestLocalTopUpFailureIsReturned(t *testing.T) {
	want := errors.New("search unavailable")
	store := &localSequenceStore{results: [][]domain.ScoredChunk{nil}, err: want}
	_, err := NewRetriever(store, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeLocal, "target", 10, domain.VectorFilter{})
	require.ErrorIs(t, err, want)
	require.Len(t, store.filters, 2)
}

func TestLocalWithoutTargetQueriesScopeOnce(t *testing.T) {
	store := &localSequenceStore{results: [][]domain.ScoredChunk{nil}}
	result, err := NewRetriever(store, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeLocal, "", 10, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, RetrievalModeGlobal, result.Mode)
	require.Len(t, store.filters, 1)
}

type legacyVectorStore struct{ domain.VectorStore }

func (legacyVectorStore) QueryAllNamespaces(context.Context, []float32, int, string) ([]domain.ScoredChunk, error) {
	return []domain.ScoredChunk{{Chunk: domain.Chunk{ID: "private", Metadata: map[string]any{"collection": "private"}}}}, nil
}
func TestCollectionRequiresFilteringStore(t *testing.T) {
	_, err := NewRetriever(legacyVectorStore{}, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeGlobal, "", 10, domain.VectorFilter{Collection: "archive"})
	require.ErrorContains(t, err, "collection filtering")
}

func TestLocalTopUpPreservesDefaultScoreTieOrder(t *testing.T) {
	chunk := func(id string, docID string, score float64) domain.ScoredChunk {
		return domain.ScoredChunk{
			Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(docID)},
			Score: score,
		}
	}
	store := &localSequenceStore{results: [][]domain.ScoredChunk{
		{chunk("003", "doc-local", 0.9)},
		{chunk("001", "doc-other", 0.9), chunk("002", "doc-other", 0.9), chunk("003", "doc-local", 0.9)},
	}}
	result, err := NewRetriever(store, nil, .7, 2).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeLocal, "doc-local", 2, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, RetrievalModeLocal, result.Mode)
	require.Len(t, result.Chunks, 2)
	require.Equal(t, []domain.ChunkID{"003", "001"}, []domain.ChunkID{result.Chunks[0].Chunk.ID, result.Chunks[1].Chunk.ID})
}

func TestAggregateDocumentScoresDeduplicatesAndOrdersDeterministically(t *testing.T) {
	chunks := []domain.ScoredChunk{
		{Chunk: domain.Chunk{ID: "a-1", DocumentID: "doc-a"}, Score: 0.88},
		{Chunk: domain.Chunk{ID: "a-2", DocumentID: "doc-a"}, Score: 0.84},
		{Chunk: domain.Chunk{ID: "b-1", DocumentID: "doc-b"}, Score: 0.88},
		{Chunk: domain.Chunk{ID: "a-3", DocumentID: "doc-a"}, Score: 0.90},
		{Chunk: domain.Chunk{ID: "c-1", DocumentID: "doc-c"}, Score: 0.65},
	}
	docs := AggregateDocumentScores(chunks)
	require.Equal(t, []DocumentCandidate{
		{DocID: "doc-a", BestScore: 0.90, ChunkCount: 3},
		{DocID: "doc-b", BestScore: 0.88, ChunkCount: 1},
		{DocID: "doc-c", BestScore: 0.65, ChunkCount: 1},
	}, docs)

	tied := AggregateDocumentScores([]domain.ScoredChunk{
		{Chunk: domain.Chunk{ID: "z-1", DocumentID: "doc-z"}, Score: 0.85},
		{Chunk: domain.Chunk{ID: "a-1", DocumentID: "doc-a"}, Score: 0.85},
	})
	require.Equal(t, []DocumentCandidate{
		{DocID: "doc-a", BestScore: 0.85, ChunkCount: 1},
		{DocID: "doc-z", BestScore: 0.85, ChunkCount: 1},
	}, tied)
}

func TestDetermineEvidenceRouteProperties(t *testing.T) {
	ret := NewRetriever(nil, nil, 0.70, 10)
	cfg := RoutingConfig{Policy: RoutingPolicyEvidence, Margin: 0.08, Calibrated: true}

	t.Run("missing calibration forces global", func(t *testing.T) {
		decision := ret.DetermineEvidenceRoute(RoutingConfig{Policy: RoutingPolicyEvidence, Calibrated: false}, QuerySignals{}, []DocumentCandidate{{DocID: "a", BestScore: 0.95}}, EntityDecision{DocumentID: "a"})
		require.Equal(t, RetrievalModeGlobal, decision.Mode)
		require.Equal(t, RouteReasonMissingCalibration, decision.Reason)
		require.Empty(t, decision.LocalDocumentID)
		require.True(t, ValidRouteReason(decision.Reason))
	})

	t.Run("exact tie selects global even with zero margin", func(t *testing.T) {
		zeroCfg := RoutingConfig{Policy: RoutingPolicyEvidence, Margin: 0, Calibrated: true}
		decision := ret.DetermineEvidenceRoute(zeroCfg, QuerySignals{}, []DocumentCandidate{
			{DocID: "a", BestScore: 0.88},
			{DocID: "b", BestScore: 0.88},
		}, EntityDecision{})
		require.Equal(t, RetrievalModeGlobal, decision.Mode)
		require.Equal(t, RouteReasonAmbiguousMargin, decision.Reason)
		require.Empty(t, decision.LocalDocumentID)
	})

	t.Run("a name resolves a score tie regardless of document ID order", func(t *testing.T) {
		zeroCfg := RoutingConfig{Policy: RoutingPolicyEvidence, Margin: 0, Calibrated: true}
		docs := []DocumentCandidate{{DocID: "a", BestScore: 0.88}, {DocID: "b", BestScore: 0.88}}
		for _, focus := range []string{"a", "b"} {
			decision := ret.DetermineEvidenceRoute(zeroCfg, QuerySignals{}, docs, EntityDecision{DocumentID: focus})
			require.Equal(t, RetrievalModeLocal, decision.Mode)
			require.Equal(t, focus, decision.LocalDocumentID)
		}
	})

	t.Run("small lead selects global and strong lead selects local", func(t *testing.T) {
		closeDocs := []DocumentCandidate{{DocID: "a", BestScore: 0.85}, {DocID: "b", BestScore: 0.79}}
		d := ret.DetermineEvidenceRoute(cfg, QuerySignals{}, closeDocs, EntityDecision{})
		require.Equal(t, RetrievalModeGlobal, d.Mode)
		require.Equal(t, RouteReasonAmbiguousMargin, d.Reason)

		clearDocs := []DocumentCandidate{{DocID: "a", BestScore: 0.85}, {DocID: "b", BestScore: 0.76}}
		d = ret.DetermineEvidenceRoute(cfg, QuerySignals{}, clearDocs, EntityDecision{})
		require.Equal(t, RetrievalModeLocal, d.Mode)
		require.Equal(t, RouteReasonStrongLead, d.Reason)
		require.Equal(t, "a", d.LocalDocumentID)
	})

	t.Run("single visible document above threshold selects local", func(t *testing.T) {
		d := ret.DetermineEvidenceRoute(cfg, QuerySignals{}, []DocumentCandidate{{DocID: "a", BestScore: 0.75, ChunkCount: 4}}, EntityDecision{})
		require.Equal(t, RetrievalModeLocal, d.Mode)
		require.Equal(t, RouteReasonStrongLead, d.Reason)
		require.Equal(t, "a", d.LocalDocumentID)
	})

	t.Run("low score below threshold selects global", func(t *testing.T) {
		d := ret.DetermineEvidenceRoute(cfg, QuerySignals{}, []DocumentCandidate{{DocID: "a", BestScore: 0.68}, {DocID: "b", BestScore: 0.40}}, EntityDecision{})
		require.Equal(t, RetrievalModeGlobal, d.Mode)
		require.Equal(t, RouteReasonLowScore, d.Reason)
	})

	t.Run("negated and ambiguous entities select global", func(t *testing.T) {
		docs := []DocumentCandidate{{DocID: "a", BestScore: 0.90}, {DocID: "b", BestScore: 0.50}}
		d := ret.DetermineEvidenceRoute(cfg, QuerySignals{}, docs, EntityDecision{Negated: true})
		require.Equal(t, RetrievalModeGlobal, d.Mode)
		require.Equal(t, RouteReasonNegatedEntity, d.Reason)

		d = ret.DetermineEvidenceRoute(cfg, QuerySignals{}, docs, EntityDecision{Ambiguous: true})
		require.Equal(t, RetrievalModeGlobal, d.Mode)
		require.Equal(t, RouteReasonAmbiguousEntities, d.Reason)
	})

	t.Run("sparse local top-up preserves collection and doc_type filters", func(t *testing.T) {
		store := &localScopedStore{FakeVectorStore: memory.NewFakeVectorStore()}
		require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "a-1", DocumentID: "a", Embedding: []float32{1, 0}, Metadata: map[string]any{"collection": "tenant-1", "doc_type": "guide"}},
			{ID: "b-1", DocumentID: "b", Embedding: []float32{.9, .1}, Metadata: map[string]any{"collection": "tenant-1", "doc_type": "guide"}},
			{ID: "other-col", DocumentID: "c", Embedding: []float32{1, 0}, Metadata: map[string]any{"collection": "tenant-2", "doc_type": "guide"}},
		}))
		filter := domain.VectorFilter{Collection: "tenant-1", DocType: "guide", DocumentIDs: []string{"a", "b"}}
		res, err := NewRetriever(store, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1, 0}, RetrievalModeLocal, "a", 10, filter)
		require.NoError(t, err)
		require.Len(t, store.filters, 2)
		require.Equal(t, filter, store.filters[1])
		for _, sc := range res.Chunks {
			require.Equal(t, "tenant-1", sc.Chunk.Metadata["collection"])
			require.NotEqual(t, domain.DocumentID("c"), sc.Chunk.DocumentID)
		}
	})
}

func TestEvidenceLocalSearchesEveryStoredSpelling(t *testing.T) {
	const target, upper = "aaaaaaaa-1111-4222-8333-444444444444", "AAAAAAAA-1111-4222-8333-444444444444"
	for _, tt := range []struct {
		name    string
		keys    []string
		allowed []string
		want    []string
		mode    RetrievalMode
	}{
		{name: "canonical only", want: []string{target}, mode: RetrievalModeLocal},
		{name: "one stored spelling", keys: []string{upper}, want: []string{upper}, mode: RetrievalModeLocal},
		{name: "both spellings in one filter", keys: []string{upper, target}, want: []string{upper, target}, mode: RetrievalModeLocal},
		{name: "authorized target", keys: []string{target}, allowed: []string{target}, want: []string{target}, mode: RetrievalModeLocal},
		{name: "target outside the allowlist", keys: []string{upper}, allowed: []string{"other"}, want: nil, mode: RetrievalModeGlobal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &localSequenceStore{results: [][]domain.ScoredChunk{nil, nil}}
			filter := domain.VectorFilter{Collection: "archive", DocType: "guide", DocumentIDs: tt.allowed}
			result, err := NewRetriever(store, nil, .7, 3).RetrieveEvidenceLocal(t.Context(), []float32{1, 0}, target, tt.keys, 3, filter)
			require.NoError(t, err)
			require.Equal(t, tt.mode, result.Mode)
			require.Len(t, store.filters, 1, "a targeted evidence search never tops up from the scope")
			require.Equal(t, "archive", store.filters[0].Collection)
			require.Equal(t, "guide", store.filters[0].DocType)
			if tt.mode == RetrievalModeLocal {
				require.Equal(t, tt.want, store.filters[0].DocumentIDs)
			} else {
				require.Equal(t, tt.allowed, store.filters[0].DocumentIDs)
			}
		})
	}
}

// rankedStore ranks a fixed corpus by score and records every search filter.
type rankedStore struct {
	domain.VectorStore
	corpus  []domain.ScoredChunk
	filters []domain.VectorFilter
	calls   []string
}

func (s *rankedStore) rank(kind string, k int, f domain.VectorFilter) []domain.ScoredChunk {
	s.filters = append(s.filters, f)
	s.calls = append(s.calls, fmt.Sprintf("%s k=%d docs=%v", kind, k, f.DocumentIDs))
	var out []domain.ScoredChunk
	for _, sc := range s.corpus {
		if f.DocumentIDs == nil || slices.Contains(f.DocumentIDs, string(sc.Chunk.DocumentID)) {
			out = append(out, sc)
		}
	}
	slices.SortStableFunc(out, func(a, b domain.ScoredChunk) int { return cmp.Compare(b.Score, a.Score) })
	return out[:min(k, len(out))]
}

func (s *rankedStore) QueryFiltered(_ context.Context, _ []float32, k int, f domain.VectorFilter) ([]domain.ScoredChunk, error) {
	return s.rank("filtered", k, f), nil
}

type exactRankedStore struct{ *rankedStore }

func (s exactRankedStore) QueryFilteredWithExactness(_ context.Context, _ []float32, k int, f domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	return s.rank("exact", k, f), true, nil
}

func scored(doc string, i int, score float64) domain.ScoredChunk {
	return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("%s-%d", doc, i)), DocumentID: domain.DocumentID(doc)}, Score: score}
}

// issueCorpus ranks a document the question does not name above the routed one.
func issueCorpus() []domain.ScoredChunk {
	return []domain.ScoredChunk{
		scored("manual", 0, .80), scored("manual", 1, .79), scored("manual", 2, .78),
		scored("contract", 0, .70), scored("contract", 1, .60), scored("contract", 2, .50), scored("contract", 3, .40),
	}
}

func chunkIDs(chunks []domain.ScoredChunk) []string {
	ids := make([]string, len(chunks))
	for i, sc := range chunks {
		ids[i] = string(sc.Chunk.ID)
	}
	return ids
}

func TestLocalSmallLimitKeepsRoutedDocument(t *testing.T) {
	for _, exact := range []bool{false, true} {
		for _, limit := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("exact=%t limit=%d", exact, limit), func(t *testing.T) {
				store := &rankedStore{corpus: issueCorpus()}
				var vs domain.VectorStore = store
				if exact {
					vs = exactRankedStore{store}
				}
				result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", limit, domain.VectorFilter{})
				require.NoError(t, err)
				require.Equal(t, RetrievalModeLocal, result.Mode)
				want := []string{"contract-0", "contract-1", "contract-2"}[:limit]
				require.Equal(t, want, chunkIDs(result.Chunks))
				require.Equal(t, .70, result.TopScore)
				require.Len(t, store.filters, 1, "no scope-wide top-up when the routed document fills the limit")
			})
		}
	}
}

func TestLocalSparseRoutedDocumentStillTopsUp(t *testing.T) {
	corpus := []domain.ScoredChunk{scored("manual", 0, .80), scored("manual", 1, .79), scored("manual", 2, .78), scored("contract", 0, .70)}
	for _, tc := range []struct {
		target string
		limit  int
		want   []string
	}{
		{"contract", 2, []string{"contract-0", "manual-0"}},
		{"contract", 4, []string{"contract-0", "manual-0", "manual-1", "manual-2"}},
		{"missing", 1, []string{"manual-0"}},
	} {
		for _, exact := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s limit=%d exact=%t", tc.target, tc.limit, exact), func(t *testing.T) {
				store := &rankedStore{corpus: corpus}
				var vs domain.VectorStore = store
				if exact {
					vs = exactRankedStore{store}
				}
				result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, tc.target, tc.limit, domain.VectorFilter{})
				require.NoError(t, err)
				require.Equal(t, tc.want, chunkIDs(result.Chunks))
				require.Len(t, store.filters, 2)
				require.Equal(t, domain.VectorFilter{}, store.filters[1])
			})
		}
	}
}

// localRuleOracle restates the documented LOCAL rule: the routed document's
// hits stand alone when they reach min(3, limit); otherwise they come first and
// the rest of the scope follows in its own order.
func localRuleOracle(corpus []domain.ScoredChunk, target string, allowed []string, limit int) (ids []string, mode RetrievalMode, searches int) {
	rank := func(docs []string, k int) []domain.ScoredChunk {
		var out []domain.ScoredChunk
		for _, sc := range corpus {
			if docs == nil || slices.Contains(docs, string(sc.Chunk.DocumentID)) {
				out = append(out, sc)
			}
		}
		slices.SortStableFunc(out, func(a, b domain.ScoredChunk) int { return cmp.Compare(b.Score, a.Score) })
		return out[:min(k, len(out))]
	}
	if allowed != nil && !slices.Contains(allowed, target) {
		return chunkIDs(rank(allowed, limit)), RetrievalModeGlobal, 1
	}
	local := rank([]string{target}, limit)
	if len(local) >= min(3, limit) {
		return chunkIDs(local), RetrievalModeLocal, 1
	}
	topUp := slices.DeleteFunc(rank(allowed, limit), func(sc domain.ScoredChunk) bool { return string(sc.Chunk.DocumentID) == target })
	merged := slices.Concat(local, topUp)
	searches = 2
	if len(allowed) == 1 {
		searches = 1 // the scope holds only the routed document
	}
	return chunkIDs(merged[:min(limit, len(merged))]), RetrievalModeLocal, searches
}

func TestLocalTopUpRuleOverGeneratedCorpora(t *testing.T) {
	pcg := rand.NewPCG(741, 1)
	intN := func(n int) int { return int(pcg.Uint64()&0x7fffffff) % n }
	for i := range 3000 {
		docs := 2 + intN(4)
		var corpus []domain.ScoredChunk
		names := make([]string, docs)
		for d := range docs {
			names[d] = fmt.Sprintf("doc-%d", d)
			for k := range 1 + intN(6) {
				corpus = append(corpus, scored(names[d], k, 0))
			}
		}
		// Distinct scores: tie order has its own tests.
		perm := make([]int, len(corpus))
		for j := range perm {
			perm[j] = j
		}
		for j := len(perm) - 1; j > 0; j-- {
			k := intN(j + 1)
			perm[j], perm[k] = perm[k], perm[j]
		}
		for j, p := range perm {
			corpus[j].Score = float64(p+1) / float64(len(corpus)+1)
		}
		target := names[intN(docs)]
		var allowed []string
		switch intN(4) {
		case 0:
			allowed = []string{target}
		case 1:
			allowed = []string{target, names[(slices.Index(names, target)+1)%docs]}
		case 2:
			allowed = []string{names[(slices.Index(names, target)+1)%docs]}
		}
		limit := 1 + intN(8)
		exact := intN(2) == 0
		store := &rankedStore{corpus: corpus}
		var vs domain.VectorStore = store
		if exact {
			vs = exactRankedStore{store}
		}
		result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, target, limit, domain.VectorFilter{DocumentIDs: allowed})
		require.NoError(t, err)
		want, mode, searches := localRuleOracle(corpus, target, allowed, limit)
		require.Equal(t, want, chunkIDs(result.Chunks), "case %d limit %d exact %t", i, limit, exact)
		require.Equal(t, mode, result.Mode, "case %d", i)
		require.Len(t, store.filters, searches, "case %d", i)
	}
}

func TestLocalSparseRoutedChunksComeFirst(t *testing.T) {
	// The other documents outrank and interleave with the two routed chunks.
	corpus := []domain.ScoredChunk{
		scored("manual", 0, .90), scored("contract", 0, .80), scored("lease", 0, .70), scored("contract", 1, .60), scored("manual", 1, .50),
	}
	set := domain.VectorFilter{Authorized: &domain.AuthorizedScope{TenantID: "t", DocumentSet: &domain.DocumentSetRef{ID: "s"}}}
	for _, path := range []struct {
		name   string
		store  func(*rankedStore) domain.VectorStore
		filter domain.VectorFilter
	}{
		{"plain", func(s *rankedStore) domain.VectorStore { return s }, domain.VectorFilter{}},
		{"exact", func(s *rankedStore) domain.VectorStore { return exactRankedStore{s} }, domain.VectorFilter{}},
		{"document set", func(s *rankedStore) domain.VectorStore { return setRankedStore{s} }, set},
	} {
		for _, tc := range []struct {
			name   string
			hidden []string
			limit  int
			want   []string
		}{
			{"every chunk visible", nil, 5, []string{"contract-0", "contract-1", "manual-0", "lease-0", "manual-1"}},
			{"limit trims the top-up", nil, 3, []string{"contract-0", "contract-1", "manual-0"}},
			{"one routed chunk removed", []string{"contract-0"}, 5, []string{"contract-1", "manual-0", "lease-0", "manual-1"}},
			{"no routed chunk left", []string{"contract-0", "contract-1"}, 5, []string{"manual-0", "lease-0", "manual-1"}},
		} {
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				store := &rankedStore{corpus: corpus}
				visible := func(_ context.Context, in []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
					return slices.DeleteFunc(slices.Clone(in), func(sc domain.ScoredChunk) bool { return slices.Contains(tc.hidden, string(sc.Chunk.ID)) }), nil
				}
				result, err := NewRetriever(path.store(store), nil, .7, 10).RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "contract", tc.limit, path.filter, visible)
				require.NoError(t, err)
				require.Equal(t, RetrievalModeLocal, result.Mode)
				require.Equal(t, tc.want, chunkIDs(result.Chunks))
				require.Len(t, store.filters, 2)
			})
		}
	}
}

// setRankedStore joins document sets like the relation stores.
type setRankedStore struct{ *rankedStore }

func (setRankedStore) GrantScope() domain.GrantScopeKind { return domain.GrantScopeRelation }
func (setRankedStore) SupportsDocumentSets() bool        { return true }

func TestLocalTopUpGroupsRoutedChunkFoundByScopeSearch(t *testing.T) {
	scored := func(id, documentID string, score float64) domain.ScoredChunk {
		return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(documentID)}, Score: score}
	}
	store := &localSequenceStore{results: [][]domain.ScoredChunk{
		{scored("contract-0", "contract", .6)},
		{scored("manual-0", "manual", .9), scored("contract-1", "contract", .8), scored("contract-0", "contract", .6), scored("manual-1", "manual", .5)},
	}}
	result, err := NewRetriever(store, nil, .7, 10).RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, []string{"contract-1", "contract-0", "manual-0", "manual-1"}, chunkIDs(result.Chunks))
}

// hideRouted is a visibility check that removes the hidden chunks and counts
// its calls.
func hideRouted(lookups *int, hidden ...string) func(context.Context, []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	return func(_ context.Context, in []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		*lookups++
		return slices.DeleteFunc(slices.Clone(in), func(sc domain.ScoredChunk) bool { return slices.Contains(hidden, string(sc.Chunk.ID)) }), nil
	}
}

func TestLocalTopUpCountsVisibleRoutedChunks(t *testing.T) {
	for _, tc := range []struct {
		name              string
		hidden            []string
		limit             int
		want              []string
		searches, lookups int
	}{
		{"nothing removed", nil, 5, []string{"contract-0", "contract-1", "contract-2", "contract-3"}, 1, 1},
		{"three left", []string{"contract-0"}, 5, []string{"contract-1", "contract-2", "contract-3"}, 1, 1},
		{"two left", []string{"contract-0", "contract-1"}, 5, []string{"contract-2", "contract-3", "manual-0", "manual-1", "manual-2"}, 2, 2},
		{"none left", []string{"contract-0", "contract-1", "contract-2", "contract-3"}, 5, []string{"manual-0", "manual-1", "manual-2"}, 2, 2},
		{"limit of one", []string{"contract-0"}, 1, []string{"manual-0"}, 2, 2},
		{"limit of two", []string{"contract-0"}, 2, []string{"contract-1", "manual-0"}, 2, 2},
	} {
		for _, exact := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s exact=%t", tc.name, exact), func(t *testing.T) {
				store := &rankedStore{corpus: issueCorpus()}
				var vs domain.VectorStore = store
				if exact {
					vs = exactRankedStore{store}
				}
				lookups := 0
				result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "contract", tc.limit, domain.VectorFilter{}, hideRouted(&lookups, tc.hidden...))
				require.NoError(t, err)
				require.Equal(t, RetrievalModeLocal, result.Mode)
				require.Equal(t, tc.want, chunkIDs(result.Chunks))
				require.Len(t, store.filters, tc.searches)
				require.Equal(t, tc.lookups, lookups)
			})
		}
	}
}

func TestLocalSparseTopUpKeepsOneLookup(t *testing.T) {
	store := &rankedStore{corpus: []domain.ScoredChunk{scored("manual", 0, .80), scored("contract", 0, .70)}}
	lookups := 0
	result, err := NewRetriever(store, nil, .7, 10).RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 5, domain.VectorFilter{}, hideRouted(&lookups))
	require.NoError(t, err)
	require.Equal(t, []string{"contract-0", "manual-0"}, chunkIDs(result.Chunks))
	require.Len(t, store.filters, 2)
	require.Equal(t, 1, lookups)
}

func TestLocalTopUpLooksPastRemovedChunksOfOnlyDocument(t *testing.T) {
	var corpus []domain.ScoredChunk
	for i := range 6 {
		corpus = append(corpus, scored("contract", i, .9-float64(i)/100))
	}
	for _, exact := range []bool{false, true} {
		t.Run(fmt.Sprintf("exact=%t", exact), func(t *testing.T) {
			store := &rankedStore{corpus: corpus}
			var vs domain.VectorStore = store
			kind := "filtered"
			if exact {
				vs, kind = exactRankedStore{store}, "exact"
			}
			lookups := 0
			result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 4, domain.VectorFilter{DocumentIDs: []string{"contract"}}, hideRouted(&lookups, "contract-0", "contract-1"))
			require.NoError(t, err)
			require.Equal(t, []string{"contract-2", "contract-3", "contract-4", "contract-5"}, chunkIDs(result.Chunks))
			require.Equal(t, []string{kind + " k=4 docs=[contract]", kind + " k=6 docs=[contract]"}, store.calls)
		})
	}
}

func TestLocalTopUpChecksEveryReturnedChunk(t *testing.T) {
	// manual-0 and contract-3 stop being visible after the first check.
	store := &rankedStore{corpus: issueCorpus()}
	lookups := 0
	visible := func(ctx context.Context, in []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		hidden := []string{"contract-0", "contract-1"}
		if lookups > 0 {
			hidden = append(hidden, "contract-3", "manual-0")
		}
		return hideRouted(&lookups, hidden...)(ctx, in)
	}
	result, err := NewRetriever(store, nil, .7, 10).RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "contract", 5, domain.VectorFilter{}, visible)
	require.NoError(t, err)
	require.Equal(t, []string{"contract-2", "manual-1", "manual-2"}, chunkIDs(result.Chunks))
	require.Equal(t, 2, lookups)
}

// failingTopUpStore fails every search after the first one.
type failingTopUpStore struct {
	*rankedStore
	err error
}

func (s failingTopUpStore) QueryFiltered(ctx context.Context, e []float32, k int, f domain.VectorFilter) ([]domain.ScoredChunk, error) {
	out, err := s.rankedStore.QueryFiltered(ctx, e, k, f)
	if len(s.filters) > 1 {
		return nil, s.err
	}
	return out, err
}

func TestLocalTopUpAfterRemovalReturnsFailures(t *testing.T) {
	failure := errors.New("unavailable")
	for _, tc := range []struct {
		name     string
		failAt   int
		store    error
		cancel   bool
		want     error
		searches int
	}{
		{name: "first check fails", failAt: 1, want: failure, searches: 1},
		{name: "deadline passes during the first check", failAt: 1, cancel: true, want: context.Canceled, searches: 1},
		{name: "top-up search fails", store: failure, want: failure, searches: 2},
		{name: "second check fails", failAt: 2, want: failure, searches: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := &rankedStore{corpus: issueCorpus()}
			var vs domain.VectorStore = store
			if tc.store != nil {
				vs = failingTopUpStore{store, tc.store}
			}
			lookups := 0
			result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithVisibility(ctx, []float32{1}, RetrievalModeLocal, "contract", 5, domain.VectorFilter{},
				func(ctx context.Context, in []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
					out, _ := hideRouted(&lookups, "contract-0", "contract-1")(ctx, in)
					if tc.cancel {
						cancel()
						return nil, ctx.Err()
					}
					if lookups == tc.failAt {
						return nil, failure
					}
					return out, nil
				})
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, result)
			require.Len(t, store.filters, tc.searches)
		})
	}
}

func TestLocalTopUpLooksPastRemovedChunks(t *testing.T) {
	// The removed routed chunks rank first in the scope as well.
	corpus := []domain.ScoredChunk{
		scored("contract", 0, .95), scored("contract", 1, .94), scored("contract", 2, .93), scored("contract", 3, .92),
		scored("manual", 0, .80), scored("manual", 1, .79), scored("manual", 2, .78), scored("manual", 3, .77), scored("manual", 4, .76),
	}
	all := []string{"contract-0", "contract-1", "contract-2", "contract-3"}
	for _, tc := range []struct {
		name   string
		hosted bool
		hidden []string
		limit  int
		want   []string
		topUpK int
	}{
		{"every routed chunk removed", false, all, 4, []string{"manual-0", "manual-1", "manual-2", "manual-3"}, 8},
		{"one routed chunk left", false, all[:3], 4, []string{"contract-3", "manual-0", "manual-1", "manual-2"}, 7},
		{"hosted response limit", true, all, 4, []string{"manual-0"}, 5},
		{"limit above the hosted one", true, all, 8, []string{"manual-0", "manual-1", "manual-2", "manual-3"}, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &rankedStore{corpus: corpus}
			var vs domain.VectorStore = store
			if tc.hosted {
				vs = refillRankedStore{store}
			}
			lookups := 0
			result, err := NewRetriever(vs, nil, .7, 10).RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "contract", tc.limit, domain.VectorFilter{}, hideRouted(&lookups, tc.hidden...))
			require.NoError(t, err)
			require.Equal(t, tc.want, chunkIDs(result.Chunks))
			require.Len(t, store.calls, 2)
			require.Contains(t, store.calls[1], fmt.Sprintf("k=%d docs=[]", tc.topUpK))
		})
	}
}
