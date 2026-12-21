package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

type localRecordingStore struct {
	*memory.FakeVectorStore
	filters  []domain.VectorFilter
	probeErr error
}

func (s *localRecordingStore) QueryFiltered(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.filters = append(s.filters, filter)
	if len(s.filters) == 1 && s.probeErr != nil {
		return nil, s.probeErr
	}
	return s.FakeVectorStore.QueryFiltered(ctx, embedding, topK, filter)
}

func TestLocalRetrievalUsesRoutedDocument(t *testing.T) {
	for _, tt := range []struct {
		name, query, want string
		visible           map[string]struct{}
	}{
		{name: "named entity", query: "Cedar Archive", want: "cedar"},
		{name: "best match", query: "opening hours", want: "other"},
		{name: "best visible match", query: "opening hours", want: "cedar", visible: map[string]struct{}{"cedar": {}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore()}
			require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{
				{ID: "cedar-1", DocumentID: "cedar", Embedding: []float32{.8, .6}},
				{ID: "cedar-2", DocumentID: "cedar", Embedding: []float32{.6, .8}},
				{ID: "cedar-3", DocumentID: "cedar", Embedding: []float32{0, 1}},
				{ID: "other-1", DocumentID: "other", Embedding: []float32{1, 0}},
				{ID: "other-2", DocumentID: "other", Embedding: []float32{.9, .1}},
				{ID: "other-3", DocumentID: "other", Embedding: []float32{.9, .2}},
			}))
			emb := &scopeCountingEmbedder{}
			ret := retriever.NewRetriever(store, emb, .7, 10)
			var visibility domain.DocumentVisibility
			if tt.visible != nil {
				visibility = scopeVisibility{visible: tt.visible}
			}
			previews := &scopePreviews{values: map[string]string{"cedar": "Cedar Archive stores records."}}
			qc := &QueryContext{OriginalQuery: tt.query, SubQueries: []string{tt.query}}
			require.NoError(t, NewRoutingStageWithScope(ret, visibility, previews).Run(t.Context(), qc))
			require.NoError(t, NewRetrievalStageWithVisibility(ret, visibility).Run(t.Context(), qc))
			require.Equal(t, "LOCAL", qc.RetrievalMode)
			require.Len(t, qc.RetrievedChunks, 3)
			for _, sc := range qc.RetrievedChunks {
				require.Equal(t, domain.DocumentID(tt.want), sc.Chunk.DocumentID)
			}
			require.Len(t, store.filters, 2)
			require.Equal(t, []string{tt.want}, store.filters[1].DocumentIDs)
			require.Equal(t, 1, emb.calls)
		})
	}
}

func TestLocalTopsUpFromGlobal(t *testing.T) {
	store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore()}
	require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{
		{ID: "cedar-1", DocumentID: "cedar", Embedding: []float32{.8, .6}, Metadata: map[string]any{"doc_type": "report"}},
		{ID: "other-1", DocumentID: "other", Embedding: []float32{1, 0}, Metadata: map[string]any{"doc_type": "report"}},
		{ID: "other-2", DocumentID: "other", Embedding: []float32{.9, .1}, Metadata: map[string]any{"doc_type": "report"}},
		{ID: "private", DocumentID: "private", Embedding: []float32{1, 0}, Metadata: map[string]any{"doc_type": "report"}},
		{ID: "wrong-type", DocumentID: "cedar", Embedding: []float32{1, 0}, Metadata: map[string]any{"doc_type": "note"}},
	}))
	ret := retriever.NewRetriever(store, &scopeCountingEmbedder{}, .7, 10)
	previews := &scopePreviews{values: map[string]string{"cedar": "Cedar Archive stores records."}}
	qc := &QueryContext{OriginalQuery: "Cedar Archive", MaxChunks: 3, AllowedDocumentIDs: []string{"cedar", "other"}, FilterDocType: "report"}
	require.NoError(t, NewRoutingStageWithScope(ret, nil, previews).Run(t.Context(), qc))
	require.NoError(t, NewRetrievalStage(ret).Run(t.Context(), qc))
	require.Len(t, store.filters, 3)
	require.Equal(t, []string{"cedar"}, store.filters[1].DocumentIDs)
	require.Equal(t, store.filters[0], store.filters[2])
	require.Equal(t, "report", store.filters[1].DocType)
	require.Len(t, qc.RetrievedChunks, 3)
	require.Equal(t, domain.ChunkID("cedar-1"), qc.RetrievedChunks[0].Chunk.ID)
	require.Equal(t, domain.ChunkID("other-1"), qc.RetrievedChunks[1].Chunk.ID)
	require.Equal(t, domain.ChunkID("other-2"), qc.RetrievedChunks[2].Chunk.ID)
}

func TestExplicitLocalProbesForTarget(t *testing.T) {
	store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore()}
	require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{{ID: "one", DocumentID: "cedar", Embedding: []float32{0, 1}}}))
	emb := &scopeCountingEmbedder{}
	ret := retriever.NewRetriever(store, emb, .7, 10)
	qc := &QueryContext{OriginalQuery: "opening hours", RequestedMode: "LoCaL", SubQueries: []string{"hours", "location"}}
	require.NoError(t, NewRoutingStage(ret).Run(t.Context(), qc))
	require.Len(t, store.filters, 1)
	require.Len(t, qc.Candidates, 1)
	require.Equal(t, "LOCAL", qc.RetrievalMode)
	require.Equal(t, 1, emb.calls)
}

func TestLocalWithoutCandidateUsesGlobal(t *testing.T) {
	for _, requested := range []string{"auto", "local"} {
		for _, reason := range []string{"empty", "invisible", "probe failure"} {
			t.Run(requested+"/"+reason, func(t *testing.T) {
				store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore()}
				if reason == "invisible" {
					require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{{ID: "one", DocumentID: "hidden", Embedding: []float32{1, 0}}}))
				}
				if reason == "probe failure" {
					store.probeErr = errors.New("search unavailable")
				}
				ret := retriever.NewRetriever(store, &scopeCountingEmbedder{}, 0, 10)
				qc := &QueryContext{OriginalQuery: "opening hours", RequestedMode: requested}
				require.NoError(t, NewRoutingStageWithScope(ret, scopeVisibility{visible: map[string]struct{}{}}, nil).Run(t.Context(), qc))
				require.Equal(t, "GLOBAL", qc.RetrievalMode)
				require.NotEmpty(t, qc.QueryEmbedding)
			})
		}
	}
}

func TestCollectionScopesRoutingAndLocalRetrieval(t *testing.T) {
	store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore()}
	require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{
		{ID: "a1", DocumentID: "a", Embedding: []float32{.8, .6}, Metadata: map[string]any{"collection": "archive"}},
		{ID: "b1", DocumentID: "b", Embedding: []float32{1, 0}, Metadata: map[string]any{"collection": "private"}},
	}))
	ret := retriever.NewRetriever(store, &scopeCountingEmbedder{}, .7, 10)
	qc := &QueryContext{OriginalQuery: "opening hours", SubQueries: []string{"opening hours"}, Collection: "archive", RequestedMode: "local", MaxChunks: 3}
	require.NoError(t, NewRoutingStage(ret).Run(t.Context(), qc))
	require.Equal(t, "a", qc.LocalDocumentID)
	require.NoError(t, NewRetrievalStage(ret).Run(t.Context(), qc))
	require.Len(t, qc.RetrievedChunks, 1)
	require.Equal(t, domain.DocumentID("a"), qc.RetrievedChunks[0].Chunk.DocumentID)
	require.GreaterOrEqual(t, len(store.filters), 2)
	for _, filter := range store.filters {
		require.Equal(t, "archive", filter.Collection)
	}
}

// routedCorpusStore returns fixed scores so a named document can rank below another.
type routedCorpusStore struct {
	domain.VectorStore
	corpus   []domain.ScoredChunk
	searches []string
}

func (s *routedCorpusStore) QueryFiltered(_ context.Context, _ []float32, k int, f domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.searches = append(s.searches, fmt.Sprintf("k=%d docs=%v", k, f.DocumentIDs))
	var out []domain.ScoredChunk
	for _, sc := range s.corpus {
		if f.DocumentIDs == nil || slices.Contains(f.DocumentIDs, string(sc.Chunk.DocumentID)) {
			out = append(out, sc)
		}
	}
	slices.SortStableFunc(out, func(a, b domain.ScoredChunk) int { return cmp.Compare(b.Score, a.Score) })
	return out[:min(k, len(out))], nil
}

type routedEmbedder struct{}

func (routedEmbedder) Embed(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }

type routedPreviews map[string]string

func (p routedPreviews) DocumentPreviews(_ context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		if preview, ok := p[id]; ok {
			out[id] = preview
		}
	}
	return out, nil
}

func namedDocumentCorpus() []domain.ScoredChunk {
	chunk := func(doc string, i int, score float64) domain.ScoredChunk {
		return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("%s-%d", doc, i)), DocumentID: domain.DocumentID(doc), Index: i, Text: fmt.Sprintf("%s passage %d.", doc, i)}, Score: score}
	}
	return []domain.ScoredChunk{
		chunk("warehouse-manual", 0, .80), chunk("warehouse-manual", 1, .79), chunk("warehouse-manual", 2, .78),
		chunk("acme-contract", 0, .70), chunk("acme-contract", 1, .60), chunk("acme-contract", 2, .50), chunk("acme-contract", 3, .40),
	}
}

var namedDocumentPreviews = routedPreviews{
	"acme-contract":    "Acme Supply Contract terms and conditions",
	"warehouse-manual": "warehouse safety manual",
}

const namedDocumentQuestion = "What does the Acme Supply Contract say about termination?"

func TestExplicitLocalSmallLimitKeepsNamedDocument(t *testing.T) {
	for _, tc := range []struct {
		policy retriever.RoutingPolicy
		mode   string
		reason retriever.RouteReason
	}{
		{retriever.RoutingPolicyLegacy, "local", retriever.RouteReasonExplicitLocal},
		{retriever.RoutingPolicyLegacy, "auto", retriever.RouteReasonNamedEntity},
		{retriever.RoutingPolicyEvidence, "local", retriever.RouteReasonExplicitLocal},
	} {
		for _, limit := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("%s %s limit=%d", tc.policy, tc.mode, limit), func(t *testing.T) {
				store := &routedCorpusStore{corpus: namedDocumentCorpus()}
				ret := retriever.NewRetriever(store, routedEmbedder{}, .99, 10)
				cfg := RoutingConfig{Policy: tc.policy, Margin: .3, Calibrated: true}
				qc := &QueryContext{OriginalQuery: namedDocumentQuestion, RequestedMode: tc.mode, MaxChunks: limit}
				_, err := RunRetrievalPipeline(t.Context(), qc, []QueryStage{NewDecomposeStage(), NewRoutingStageWithConfig(ret, nil, namedDocumentPreviews, cfg), NewRetrievalStage(ret)})
				require.NoError(t, err)
				require.Equal(t, "LOCAL", qc.RetrievalMode)
				require.Equal(t, tc.reason, qc.RouteReason)
				require.Equal(t, "acme-contract", qc.LocalDocumentID)
				var docs []domain.DocumentID
				for _, sc := range qc.RetrievedChunks {
					docs = append(docs, sc.Chunk.DocumentID)
				}
				require.Equal(t, slices.Repeat([]domain.DocumentID{"acme-contract"}, limit), docs)
				require.Equal(t, .70, qc.TopScore)
				require.Equal(t, []string{"k=5 docs=[]", fmt.Sprintf("k=%d docs=[acme-contract]", limit)}, store.searches)
			})
		}
	}
}

func TestExplicitLocalSmallLimitNoEvidenceFollowsRoutedDocument(t *testing.T) {
	store := &routedCorpusStore{corpus: namedDocumentCorpus()}
	ret := retriever.NewRetriever(store, routedEmbedder{}, .99, 10)
	qc := &QueryContext{OriginalQuery: namedDocumentQuestion, RequestedMode: "local", MaxChunks: 2}
	_, err := RunRetrievalPipeline(t.Context(), qc, []QueryStage{NewDecomposeStage(), NewRoutingStageWithScope(ret, nil, namedDocumentPreviews), NewRetrievalStage(ret)})
	require.NoError(t, err)
	cfg := &config.Config{BedrockFallbackModel: "fallback", MinRelevanceScore: .75}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(llm.NewFakeConverser())
	require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
	require.Equal(t, "no_evidence", qc.FinishReason)
	require.Empty(t, qc.RetrievedChunks)
	require.Zero(t, qc.TopScore)
}

// scriptedReranker returns the chunks in a fixed order of chunk IDs.
type scriptedReranker []string

func (order scriptedReranker) Rerank(_ context.Context, _ string, in []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	out := make([]domain.ScoredChunk, 0, len(in))
	for i, id := range order {
		for _, sc := range in {
			if string(sc.Chunk.ID) == id {
				relevance := 1 / float64(i+1)
				sc.RerankScore = &relevance
				out = append(out, sc)
			}
		}
	}
	return out, nil
}

// A sparse routed document reaches the model context even when every top-up
// chunk outscores it, with the same context as automatic evidence routing,
// unless reranking places other chunks first and it stays below the floor.
func TestSparseLocalContextKeepsRoutedDocument(t *testing.T) {
	passage := func(doc string, i int, score float64, text string) domain.ScoredChunk {
		return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("%s-%d", doc, i)), DocumentID: domain.DocumentID(doc), Index: i, Text: text}, Score: score}
	}
	manual := []domain.ScoredChunk{
		passage("warehouse-manual", 0, .90, "Forklift drivers inspect brakes before every shift."),
		passage("warehouse-manual", 1, .88, "Loading bays stay clear during fire drills."),
	}
	for _, tc := range []struct {
		name   string
		routed []domain.ScoredChunk
		rerank scriptedReranker
		want   []domain.ChunkID
	}{
		// The floor is .55 * .90 = .495: the leading chunk is kept below it.
		{"below the score floor", []domain.ScoredChunk{passage("acme-contract", 0, .40, "Either party may terminate with sixty days notice.")}, nil,
			[]domain.ChunkID{"acme-contract-0"}},
		{"above the score floor", []domain.ScoredChunk{
			passage("acme-contract", 0, .60, "Either party may terminate with sixty days notice."),
			passage("acme-contract", 1, .55, "Outstanding invoices fall due at termination."),
		}, nil, []domain.ChunkID{"acme-contract-0", "acme-contract-1"}},
		// Reranking takes the leading place, and with it the floor exception.
		{"reranked after the top-up and below the floor", []domain.ScoredChunk{passage("acme-contract", 0, .40, "Either party may terminate with sixty days notice.")},
			scriptedReranker{"warehouse-manual-0", "warehouse-manual-1", "acme-contract-0"}, []domain.ChunkID{"warehouse-manual-0", "warehouse-manual-1"}},
		{"reranked after the top-up", []domain.ScoredChunk{passage("acme-contract", 0, .60, "Either party may terminate with sixty days notice.")},
			scriptedReranker{"warehouse-manual-0", "warehouse-manual-1", "acme-contract-0"}, []domain.ChunkID{"acme-contract-0"}},
	} {
		for _, policy := range []string{config.SynthesisContextPolicyRanked, config.SynthesisContextPolicyDiverse} {
			t.Run(tc.name+"/"+policy, func(t *testing.T) {
				excerpts := func(routing retriever.RoutingPolicy, mode string) []domain.ChunkID {
					ret := retriever.NewRetriever(&routedCorpusStore{corpus: slices.Concat(manual, tc.routed)}, routedEmbedder{}, .99, 10)
					cfg := &config.Config{BedrockFallbackModel: "fallback", MinRelevanceScore: .35, SynthesisContextTokens: 2400, SynthesisRelativeScoreFloor: .55, SynthesisContextPolicy: policy}
					amb := llm.NewAmbassador(cfg)
					amb.SetClient(llm.NewFakeConverser())
					stages := []QueryStage{
						NewDecomposeStage(),
						NewRoutingStageWithConfig(ret, nil, namedDocumentPreviews, RoutingConfig{Policy: routing, Margin: .3, Calibrated: true}),
						NewRetrievalStage(ret),
					}
					if tc.rerank != nil {
						stages = append(stages, NewRerankStage(tc.rerank, time.Second))
					}
					qc := &QueryContext{OriginalQuery: namedDocumentQuestion, RequestedMode: mode, MaxChunks: 10}
					_, err := RunRetrievalPipeline(t.Context(), qc, append(stages, NewSynthesisStage(amb, cfg)))
					require.NoError(t, err)
					require.Equal(t, "LOCAL", qc.RetrievalMode)
					require.Equal(t, "acme-contract", qc.LocalDocumentID)
					require.Equal(t, .90, qc.TopScore)
					return candidateChunkIDs(qc.Excerpts)
				}
				want := excerpts(retriever.RoutingPolicyEvidence, "auto")
				require.Subset(t, want, tc.want)
				require.Equal(t, slices.Contains(tc.want, "acme-contract-0"), slices.Contains(want, "acme-contract-0"))
				require.Equal(t, want, excerpts(retriever.RoutingPolicyLegacy, "local"))
				require.Equal(t, want, excerpts(retriever.RoutingPolicyLegacy, "auto"))
				require.Equal(t, want, excerpts(retriever.RoutingPolicyEvidence, "local"))
			})
		}
	}
}
