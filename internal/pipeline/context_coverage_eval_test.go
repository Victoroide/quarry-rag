package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/stretchr/testify/require"
)

type contextCoverageEvalQuery struct {
	ID                 string            `json:"id"`
	Query              string            `json:"query"`
	Collection         string            `json:"collection"`
	AllowedDocumentIDs []string          `json:"allowed_document_ids"`
	RerankOrder        []string          `json:"rerank_order,omitempty"`
	RequiredFacts      []routingEvalFact `json:"required_facts"`
}

type contextCoverageOutOfScopeCheck struct {
	ID                 string   `json:"id"`
	Query              string   `json:"query"`
	Collection         string   `json:"collection"`
	AllowedDocumentIDs []string `json:"allowed_document_ids"`
	ForbiddenDocs      []string `json:"forbidden_docs"`
}

type contextCoverageEvalFixture struct {
	CorpusVersion     string                           `json:"corpus_version"`
	ChunkTokens       int                              `json:"chunk_tokens"`
	ChunkOverlap      int                              `json:"chunk_overlap"`
	MaxChunks         int                              `json:"max_chunks"`
	LocalThreshold    float64                          `json:"local_threshold"`
	ContextTokens     int                              `json:"synthesis_context_tokens"`
	RelativeFloor     float64                          `json:"synthesis_relative_score_floor"`
	Documents         []routingCorpusDoc               `json:"documents"`
	OverlapQueries    []contextCoverageEvalQuery       `json:"overlap_queries"`
	SingleFactQueries []contextCoverageEvalQuery       `json:"single_fact_queries"`
	OutOfScopeChecks  []contextCoverageOutOfScopeCheck `json:"out_of_scope_checks"`
}

func loadContextCoverageFixture(t *testing.T) contextCoverageEvalFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "context_coverage_eval.json"))
	require.NoError(t, err)
	require.Equal(t, "b2941a2e6ebd03844cbdeb8b6c05d6031feb99e948e82ccd5d3ce5cc6d961aa3", fmt.Sprintf("%x", sha256.Sum256(data)), "frozen context coverage manifest changed")
	var fix contextCoverageEvalFixture
	require.NoError(t, json.Unmarshal(data, &fix))
	require.Equal(t, "context-coverage-v2", fix.CorpusVersion)
	return fix
}

type contextEvalRunResult struct {
	qc             *QueryContext
	outOfScopeHits int
}

func candidateChunkIDs(chunks []domain.ScoredChunk) []domain.ChunkID {
	ids := make([]domain.ChunkID, len(chunks))
	for i, sc := range chunks {
		ids[i] = sc.Chunk.ID
	}
	return ids
}

func evalReranker(order []string) rerankerFunc {
	rankByKey := make(map[string]int, len(order))
	for i, key := range order {
		rankByKey[key] = i
	}
	return func(_ context.Context, _ string, in []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		out := slices.Clone(in)
		slices.SortStableFunc(out, func(a, b domain.ScoredChunk) int {
			ka := fmt.Sprintf("%s#%d", a.Chunk.DocumentID, a.Chunk.Index)
			kb := fmt.Sprintf("%s#%d", b.Chunk.DocumentID, b.Chunk.Index)
			ra, okA := rankByKey[ka]
			rb, okB := rankByKey[kb]
			switch {
			case okA && okB:
				return ra - rb
			case okA:
				return -1
			case okB:
				return 1
			default:
				return 0
			}
		})
		for i := range out {
			score := max(0.01, 1.0-0.01*float64(i))
			out[i].RerankScore = &score
		}
		return out, nil
	}
}

func runContextCoverageQueryWithRerank(
	t *testing.T,
	cs *evalCorpusStore,
	fix contextCoverageEvalFixture,
	answerMode domain.AnswerMode,
	query, collection string,
	allowed, rerankOrder []string,
) contextEvalRunResult {
	t.Helper()
	ret := retriever.NewRetriever(cs.vs, cs.emb, fix.LocalThreshold, fix.MaxChunks)
	scopedPreviews := &evalScopedPreviews{visible: cs.vis.visible, all: cs.previews.values}
	routingCfg := RoutingConfig{Policy: retriever.RoutingPolicyEvidence}
	routing := NewRoutingStageWithConfig(ret, cs.vis, scopedPreviews, routingCfg)
	retrieval := NewRetrievalStageWithVisibility(ret, cs.vis)

	cfg := &config.Config{
		BedrockFallbackModel:        "fallback",
		SynthesisContextTokens:      fix.ContextTokens,
		SynthesisRelativeScoreFloor: fix.RelativeFloor,
		SynthesisTimeout:            5 * time.Second,
	}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(llm.NewFakeConverser())
	synthesis := NewSynthesisStage(amb, cfg)

	qc := &QueryContext{
		OriginalQuery:      query,
		MaxChunks:          fix.MaxChunks,
		Collection:         collection,
		AllowedDocumentIDs: allowed,
		AnswerMode:         answerMode,
	}
	stages := []QueryStage{NewDecomposeStage(), routing, retrieval}
	if len(rerankOrder) > 0 {
		stages = append(stages, NewRerankStage(evalReranker(rerankOrder), time.Second))
	}
	stages = append(stages, synthesis)
	_, err := RunRetrievalPipeline(t.Context(), qc, stages)
	require.NoError(t, err)

	outOfScope := 0
	for _, sc := range append(append([]domain.ScoredChunk(nil), qc.RetrievedChunks...), qc.Excerpts...) {
		if _, visible := cs.vis.visible[string(sc.Chunk.DocumentID)]; !visible {
			outOfScope++
		}
		if col, _ := sc.Chunk.Metadata["collection"].(string); collection != "" && col != collection {
			outOfScope++
		}
		if allowed != nil {
			matched := false
			for _, id := range allowed {
				if id == string(sc.Chunk.DocumentID) {
					matched = true
					break
				}
			}
			if !matched {
				outOfScope++
			}
		}
	}

	return contextEvalRunResult{qc: qc, outOfScopeHits: outOfScope}
}

func TestContextCoverageScope(t *testing.T) {
	fix := loadContextCoverageFixture(t)
	docByID := make(map[string]routingCorpusDoc, len(fix.Documents))
	for _, d := range fix.Documents {
		docByID[d.ID] = d
	}
	for _, q := range append(append([]contextCoverageEvalQuery(nil), fix.OverlapQueries...), fix.SingleFactQueries...) {
		require.NotEmpty(t, q.RequiredFacts, q.ID)
		for _, fact := range q.RequiredFacts {
			doc, ok := docByID[fact.DocumentID]
			require.True(t, ok, q.ID)
			require.True(t, doc.Visible, q.ID)
			require.Contains(t, doc.Content, fact.Excerpt, q.ID)
		}
	}

	cs := buildEvalCorpusStore(t, fix.Documents, fix.ChunkTokens, fix.ChunkOverlap, 1024)

	for _, q := range fix.OverlapQueries {
		generated := runContextCoverageQueryWithRerank(t, cs, fix, domain.AnswerModeGenerated, q.Query, q.Collection, q.AllowedDocumentIDs, q.RerankOrder)
		evidence := runContextCoverageQueryWithRerank(t, cs, fix, domain.AnswerModeEvidence, q.Query, q.Collection, q.AllowedDocumentIDs, q.RerankOrder)

		require.Zero(t, generated.outOfScopeHits, q.ID)
		require.Zero(t, evidence.outOfScopeHits, q.ID)
		// Evidence mode skips reranking, so compare excerpts under equal ordering.
		if len(q.RerankOrder) == 0 {
			require.Equal(t, generated.qc.Excerpts, evidence.qc.Excerpts, q.ID)
			require.Equal(t, generated.qc.Truncated, evidence.qc.Truncated, q.ID)
		}
		if strings.HasPrefix(q.ID, "ov-precision-") {
			require.Len(t, generated.qc.RetrievedChunks, len(q.RerankOrder), q.ID)
			for i, chunk := range generated.qc.RetrievedChunks {
				require.Equal(t, q.RerankOrder[i], fmt.Sprintf("%s#%d", chunk.Chunk.DocumentID, chunk.Chunk.Index), q.ID)
			}
		}
	}

	for _, q := range fix.SingleFactQueries {
		res := runContextCoverageQueryWithRerank(t, cs, fix, domain.AnswerModeGenerated, q.Query, q.Collection, q.AllowedDocumentIDs, q.RerankOrder)
		if strings.HasPrefix(q.ID, "sq-ext-") {
			factRank := -1
			for idx, sc := range res.qc.RetrievedChunks {
				if strings.Contains(sc.Chunk.Text, q.RequiredFacts[0].Excerpt) {
					factRank = idx
					break
				}
			}
			require.Greater(t, factRank, 0, "%s must place its required fact after rank 0", q.ID)
		}
		require.Zero(t, res.outOfScopeHits, q.ID)
	}

	// Explicit out-of-scope checks for hidden documents, other collections and allowlists.
	for _, oos := range fix.OutOfScopeChecks {
		res := runContextCoverageQueryWithRerank(t, cs, fix, domain.AnswerModeGenerated, oos.Query, oos.Collection, oos.AllowedDocumentIDs, nil)
		require.Zero(t, res.outOfScopeHits, oos.ID)
		for _, sc := range append(append([]domain.ScoredChunk(nil), res.qc.RetrievedChunks...), res.qc.Excerpts...) {
			require.NotContains(t, oos.ForbiddenDocs, string(sc.Chunk.DocumentID), oos.ID)
		}
	}
}
