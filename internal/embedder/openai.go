package embedder

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"golang.org/x/sync/semaphore"
)

// OpenAIEmbedder generates bounded embeddings from an OpenAI-compatible endpoint.
type OpenAIEmbedder struct {
	http       *llm.OpenAIHTTPClient
	model      string
	dimensions int
	sem        *semaphore.Weighted
	timeout    time.Duration
	profile    *embeddinginput.Profile
}

// NewOpenAIEmbedder creates an embedder with the configured concurrency and deadline.
func NewOpenAIEmbedder(cfg *config.Config) (*OpenAIEmbedder, error) {
	transport, err := llm.NewOpenAIHTTPClient(cfg.EmbeddingBaseURL(), cfg.EmbeddingAPIKey(), cfg.EmbedConcurrency)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.OpenAIEmbeddingModel) == "" || cfg.EmbeddingDimensions < 1 || cfg.EmbeddingDimensions > 4096 || cfg.EmbedConcurrency < 1 || cfg.EmbedTimeout <= 0 {
		return nil, errors.New("openai: invalid embedding configuration")
	}
	return &OpenAIEmbedder{
		http: transport, model: cfg.OpenAIEmbeddingModel, dimensions: cfg.EmbeddingDimensions,
		sem: semaphore.NewWeighted(int64(cfg.EmbedConcurrency)), timeout: cfg.EmbedTimeout, profile: cfg.EmbeddingInputProfile,
	}, nil
}

// Embed validates dimensions, cardinality and finite values before returning a vector.
func (e *OpenAIEmbedder) Embed(ctx context.Context, text string) (_ []float32, callErr error) {
	if err := e.sem.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer e.sem.Release(1)
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	if _, err := e.profile.Check(ctx, text); err != nil {
		return nil, err
	}
	ctx, call := metrics.StartModelCall(ctx, metrics.PurposeEmbedding, metrics.ModelConfigured)
	defer func() { call.End(ctx, callErr) }()
	request := struct {
		Model          string `json:"model"`
		Input          string `json:"input"`
		EncodingFormat string `json:"encoding_format"`
	}{e.model, text, "float"}
	var response struct {
		Data []struct {
			Index     int        `json:"index"`
			Embedding []*float32 `json:"embedding"`
		} `json:"data"`
		Usage llm.InputUsage `json:"usage"`
	}
	if err := e.http.DecodeEmbedding(ctx, request, &response, e.profile != nil); err != nil {
		return nil, outage.Unanswered(caller, err)
	}
	call.Tokens(response.Usage.Tokens(), 0)
	if len(response.Data) != 1 || response.Data[0].Index != 0 {
		return nil, domain.ModelFailed(fmt.Errorf("%w: unexpected response cardinality", ErrInvalidEmbedding))
	}
	if got := len(response.Data[0].Embedding); got != e.dimensions {
		err := fmt.Errorf("%w: got %d dimensions, want %d", ErrInvalidEmbedding, got, e.dimensions)
		// Another length is a wrong EMBEDDING_DIMENSIONS; no vector at all is no usable answer.
		if got == 0 {
			err = domain.ModelFailed(err)
		}
		return nil, err
	}
	vector := make([]float32, e.dimensions)
	for i, value := range response.Data[0].Embedding {
		if value == nil || math.IsNaN(float64(*value)) || math.IsInf(float64(*value), 0) {
			return nil, domain.ModelFailed(fmt.Errorf("%w: non-finite or missing value", ErrInvalidEmbedding))
		}
		vector[i] = *value
	}
	return vector, nil
}
