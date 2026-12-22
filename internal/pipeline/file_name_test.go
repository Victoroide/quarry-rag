package pipeline

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
)

const markerFileName = "marker-file-name.pdf"

// storedNames verifies every hit and reports the stored name of its document.
type storedNames map[domain.DocumentID]string

func (s storedNames) VisibleEvidence(_ context.Context, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	visible := make([]domain.ScoredChunk, len(hits))
	for i, hit := range hits {
		hit.FileName = s[hit.Chunk.DocumentID]
		visible[i] = hit
	}
	return visible, nil
}

func (s storedNames) VisibleEvidenceWithPreviews(ctx context.Context, hits []domain.ScoredChunk, _ []string) ([]domain.ScoredChunk, map[string]string, error) {
	visible, err := s.VisibleEvidence(ctx, hits)
	return visible, nil, err
}

func TestEvidenceScopeCheckComparesFileNames(t *testing.T) {
	for _, tc := range []struct {
		name, observed, stored string
		changed                bool
	}{
		{"same name", "a.pdf", "a.pdf", false},
		{"names not requested", "", "", false},
		{"another name", "a.pdf", "b.pdf", true},
		{"name removed", "a.pdf", "", true},
		{"name added", "", "a.pdf", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := func() *QueryContext {
				return &QueryContext{EvidenceVisibility: storedNames{"doc": tc.stored},
					RetrievedChunks: []domain.ScoredChunk{{FileName: tc.observed, Chunk: domain.Chunk{ID: "a", DocumentID: "doc", Text: "text"}}}}
			}
			service, grants := query(), query()
			now := time.Now()
			grants.Authorization = authorizationAt(&now, now.Add(time.Hour), &stateAuthority{state: domain.ReadState{Active: true, Revision: 1}}, 1)
			if !tc.changed {
				require.NoError(t, service.CheckEvidenceScope(t.Context()))
				require.NoError(t, grants.CheckEvidenceScope(t.Context()))
				return
			}
			require.ErrorIs(t, service.CheckEvidenceScope(t.Context()), ErrEvidenceScopeChanged)
			require.ErrorIs(t, grants.CheckEvidenceScope(t.Context()), ErrReadAuthorityChanged)
		})
	}
}

func namedChunks(name string) []domain.ScoredChunk {
	chunks := []domain.ScoredChunk{
		refillHit("a", "doc-a", "Financial ledgers must be kept for seven years in immutable storage.", .95),
		refillHit("b", "doc-b", "Access logs must be kept for ninety days with daily verification.", .9),
		refillHit("c", "doc-c", strings.Repeat("Contractors need a badge and written approval before entry. ", 40), .85),
	}
	for i := range chunks {
		chunks[i].FileName = name
	}
	return chunks
}

func TestFileNameStaysOutOfModelRequests(t *testing.T) {
	cfg := &config.Config{LLMProvider: "bedrock", AWSRegion: "us-east-1", BedrockFallbackModel: testBedrockFallback,
		SynthesisInputProfile: "strict", SynthesisContextTokens: 2400, SynthesisTimeout: 5 * time.Second}
	send := func(name string) *calibratedBedrockDouble {
		double := &calibratedBedrockDouble{countFn: func(context.Context, string, string, []types.Message, int) (llm.CountResult, error) {
			return llm.CountResult{InputTokens: 512, Attempts: 1, Method: llm.CountMethodBedrockCountTokens}, nil
		}}
		amb := llm.NewAmbassador(cfg)
		amb.SetClient(double)
		qc := &QueryContext{OriginalQuery: "How long are records kept?", IncludeCitations: true, RetrievedChunks: namedChunks(name)}
		require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
		require.NotNil(t, double.sent)
		require.Contains(t, flattenBedrockMessages(double.sent.messages), "seven years")
		require.NotContains(t, double.sent.system+flattenBedrockMessages(double.sent.messages), markerFileName)
		return double
	}
	without, with := send(""), send(markerFileName)
	require.Equal(t, without.sent, with.sent)
	require.Equal(t, without.counted, with.counted)
}

func TestFileNameStaysOutOfRerankRequests(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	rerankers, _ := checkedRerankers(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"results":[{"index":0,"relevance_score":0.1,"relevanceScore":0.1},{"index":1,"relevance_score":0.2,"relevanceScore":0.2},{"index":2,"relevance_score":0.3,"relevanceScore":0.3}]}`)
	})
	for name, reranker := range rerankers {
		t.Run(name, func(t *testing.T) {
			bodies = nil
			for _, fileName := range []string{"", markerFileName} {
				chunks := namedChunks(fileName)
				qc := &QueryContext{OriginalQuery: "How long?", RetrievedChunks: chunks,
					EvidenceVisibility: storedNames{"doc-a": fileName, "doc-b": fileName, "doc-c": fileName}}
				require.NoError(t, NewRerankStage(reranker, checkedRerankTimeout).Run(t.Context(), qc))
				require.Equal(t, domain.ChunkID("c"), qc.RetrievedChunks[0].Chunk.ID)
				for _, hit := range qc.RetrievedChunks {
					require.Equal(t, fileName, hit.FileName, "reordering keeps each hit's name")
				}
			}
			require.Len(t, bodies, 2)
			require.Contains(t, bodies[1], "seven years")
			require.NotContains(t, bodies[1], markerFileName)
			require.Equal(t, bodies[0], bodies[1])
		})
	}
}

func TestExcerptsKeepTheirFileNames(t *testing.T) {
	names := map[domain.ChunkID]string{"a": "a.pdf", "b": "", "c": "c.pdf"}
	for _, tc := range []struct {
		name string
		cfg  config.Config
	}{
		{"ranked", config.Config{SynthesisContextPolicy: config.SynthesisContextPolicyRanked}},
		{"diverse", config.Config{SynthesisContextPolicy: config.SynthesisContextPolicyDiverse}},
		{"strict", config.Config{SynthesisInputProfile: "strict", SynthesisTimeout: 5 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.LLMProvider, cfg.AWSRegion, cfg.BedrockFallbackModel = "bedrock", "us-east-1", testBedrockFallback
			cfg.SynthesisContextTokens = 400
			amb := llm.NewAmbassador(&cfg)
			if cfg.SynthesisInputProfile == "" {
				amb.SetClient(&citationPromptRecorder{answer: "Grounded."})
			} else {
				amb.SetClient(&calibratedBedrockDouble{countFn: func(_ context.Context, _, system string, messages []types.Message, _ int) (llm.CountResult, error) {
					return llm.CountResult{InputTokens: llm.EstimateTokens(system + flattenBedrockMessages(messages)), Attempts: 1, Method: llm.CountMethodBedrockCountTokens}, nil
				}})
			}
			chunks := namedChunks("")
			for i := range chunks {
				chunks[i].FileName = names[chunks[i].Chunk.ID]
			}
			qc := &QueryContext{OriginalQuery: "How long are records kept?", RetrievedChunks: chunks}
			require.NoError(t, NewSynthesisStage(amb, &cfg).Run(t.Context(), qc))
			require.Len(t, qc.Excerpts, 3)
			require.Contains(t, qc.Truncated, true, "the budget must also produce a cut copy")
			for _, excerpt := range qc.Excerpts {
				require.Equal(t, names[excerpt.Chunk.ID], excerpt.FileName)
			}
		})
	}
}
