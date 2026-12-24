package retriever

import (
	"context"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
)

// HTTPReranker scores at most 100 candidates through a compatible rerank endpoint.
type HTTPReranker struct {
	client *llm.OpenAIHTTPClient
	model  string
}

type httpRerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type httpRerankResponse struct {
	Results []struct {
		Index          *int     `json:"index"`
		RelevanceScore *float64 `json:"relevance_score"`
	} `json:"results"`
	Usage llm.InputUsage `json:"usage"`
}

// NewHTTPReranker uses the reranking address and key, and sends no request.
func NewHTTPReranker(cfg *config.Config) (*HTTPReranker, error) {
	client, err := llm.NewOpenAIHTTPClient(cfg.RerankBaseURL, cfg.RerankAPIKey, cfg.QueryConcurrency)
	if err != nil {
		return nil, fmt.Errorf("rerank: %w", err)
	}
	return &HTTPReranker{client: client, model: cfg.RerankModel}, nil
}

// Rerank sends one request and returns candidates in descending relevance order,
// preserving vector scores. Equal relevance scores retain retrieval order;
// candidates beyond 100 follow unchanged.
func (r *HTTPReranker) Rerank(ctx context.Context, question string, chunks []domain.ScoredChunk) (_ []domain.ScoredChunk, callErr error) {
	n := min(len(chunks), maxRerankCandidates)
	if n == 0 {
		return chunks, nil
	}
	ctx, call := metrics.StartModelCall(ctx, metrics.PurposeReranking, metrics.ModelConfigured)
	defer func() { call.End(ctx, callErr) }()
	documents := make([]string, n)
	for i, chunk := range chunks[:n] {
		documents[i] = chunk.Chunk.Text
	}
	var response httpRerankResponse
	// The client checks the evidence immediately before the send.
	if err := r.client.Decode(ctx, llm.RerankPath, httpRerankRequest{Model: r.model, Query: question, Documents: documents}, &response); err != nil {
		return nil, fmt.Errorf("rerank: request: %w", err)
	}
	call.Tokens(response.Usage.Tokens(), 0)
	ranking := newRerankRanking(chunks, n)
	for _, result := range response.Results {
		if err := addRerankResult(ranking, result.Index, result.RelevanceScore); err != nil {
			return nil, err
		}
	}
	return ranking.sorted()
}
