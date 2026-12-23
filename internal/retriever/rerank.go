package retriever

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/Victoroide/quarry-rag/internal/awsconf"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentruntime/types"
)

// maxRerankCandidates is the number of candidate texts sent for one query.
const maxRerankCandidates = 100

// Reranker reorders evidence without replacing its vector similarity scores.
type Reranker interface {
	Rerank(context.Context, string, []domain.ScoredChunk) ([]domain.ScoredChunk, error)
}

// BedrockReranker scores at most 100 candidates against the original question.
type BedrockReranker struct {
	client   bedrockagentruntime.RerankAPIClient
	modelARN string
}

// NewBedrockReranker uses the shared AWS credential and retry policy.
func NewBedrockReranker(ctx context.Context, cfg *config.Config) (*BedrockReranker, error) {
	awsCfg, err := awsconf.Load(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("rerank: load aws config: %w", err)
	}
	return &BedrockReranker{client: bedrockagentruntime.NewFromConfig(awsCfg), modelARN: cfg.RerankModelARN}, nil
}

// Rerank returns candidates in descending relevance order, preserving vector scores.
// Equal relevance scores retain retrieval order; candidates beyond 100 follow unchanged.
func (r *BedrockReranker) Rerank(ctx context.Context, question string, chunks []domain.ScoredChunk) (_ []domain.ScoredChunk, callErr error) {
	n := min(len(chunks), maxRerankCandidates)
	if n == 0 {
		return chunks, nil
	}
	ctx, call := metrics.StartModelCall(ctx, metrics.PurposeReranking, metrics.ModelConfigured)
	defer func() { call.End(ctx, callErr) }()
	sources := make([]types.RerankSource, n)
	for i, chunk := range chunks[:n] {
		sources[i] = types.RerankSource{Type: types.RerankSourceTypeInline, InlineDocumentSource: &types.RerankDocument{
			Type: types.RerankDocumentTypeText, TextDocument: &types.RerankTextDocument{Text: aws.String(chunk.Chunk.Text)},
		}}
	}
	in := &bedrockagentruntime.RerankInput{
		Queries: []types.RerankQuery{{Type: types.RerankQueryContentTypeText, TextQuery: &types.RerankTextDocument{Text: aws.String(question)}}},
		Sources: sources,
		RerankingConfiguration: &types.RerankingConfiguration{
			Type: types.RerankingConfigurationTypeBedrockRerankingModel,
			BedrockRerankingConfiguration: &types.BedrockRerankingConfiguration{
				ModelConfiguration: &types.BedrockRerankingModelConfiguration{ModelArn: aws.String(r.modelARN)},
				NumberOfResults:    aws.Int32(int32(n)),
			},
		},
	}
	ranking := newRerankRanking(chunks, n)
	tokens := make(map[string]bool)
	for {
		if in.NextToken != nil {
			if err := domain.CheckEvidenceBeforeSend(ctx); err != nil {
				return nil, fmt.Errorf("rerank: page: %w", err)
			}
		}
		page, err := r.client.Rerank(ctx, in, func(o *bedrockagentruntime.Options) {
			o.HTTPClient = awsconf.GuardEvidenceSends(ctx, call.Sends(o.HTTPClient))
		})
		if err != nil {
			return nil, fmt.Errorf("rerank: request: %w", llm.BedrockCallError(err))
		}
		if page == nil {
			return nil, invalidRerank("rerank: empty response")
		}
		for _, result := range page.Results {
			if err := addRerankResult(ranking, result.Index, result.RelevanceScore); err != nil {
				return nil, err
			}
		}
		token := aws.ToString(page.NextToken)
		if token == "" {
			break
		}
		if tokens[token] {
			return nil, invalidRerank("rerank: repeated pagination token")
		}
		tokens[token] = true
		in.NextToken = aws.String(token)
	}
	return ranking.sorted()
}

// errRerankIncomplete is a response that scores fewer candidates than were sent.
var errRerankIncomplete = errors.New("rerank: incomplete results")

// invalidRerank is a response that cannot be read as scores for the candidates.
type invalidRerank string

func (e invalidRerank) Error() string { return string(e) }

// rerankRanking collects the results of one query under the rules shared by all
// rerankers. It works on a copy, so a rejected response leaves the input unchanged.
type rerankRanking struct {
	chunks []domain.ScoredChunk
	seen   []bool
	count  int
}

// newRerankRanking expects one result for each of the first n chunks.
func newRerankRanking(chunks []domain.ScoredChunk, n int) *rerankRanking {
	return &rerankRanking{chunks: slices.Clone(chunks), seen: make([]bool, n)}
}

// addRerankResult records one result. The index must be in range and new, and the
// score finite.
func addRerankResult[I int | int32, S float32 | float64](r *rerankRanking, index *I, relevance *S) error {
	if index == nil || relevance == nil {
		return invalidRerank("rerank: missing result index or score")
	}
	i, score := int(*index), float64(*relevance)
	if i < 0 || i >= len(r.seen) || r.seen[i] || math.IsNaN(score) || math.IsInf(score, 0) {
		return invalidRerank("rerank: invalid result index or score")
	}
	r.seen[i] = true
	r.count++
	r.chunks[i].RerankScore = &score
	return nil
}

// sorted returns the scored chunks in descending relevance order, with ties in
// retrieval order, followed by the chunks that were not sent.
func (r *rerankRanking) sorted() ([]domain.ScoredChunk, error) {
	if r.count != len(r.seen) {
		return nil, errRerankIncomplete
	}
	slices.SortStableFunc(r.chunks[:len(r.seen)], func(a, b domain.ScoredChunk) int {
		return cmp.Compare(*b.RerankScore, *a.RerankScore)
	})
	return r.chunks, nil
}
