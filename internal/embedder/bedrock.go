// Package embedder provides embedding generation using AWS Bedrock Titan Embed V2.
package embedder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/awsconf"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/smithy-go"
	"golang.org/x/sync/semaphore"
)

// titanEmbedRequest is the JSON payload for Titan Embeddings V2.
type titanEmbedRequest struct {
	InputText  string `json:"inputText"`
	Dimensions int    `json:"dimensions,omitempty"`
	Normalize  bool   `json:"normalize"`
}

// titanEmbedResponse is the JSON response from Titan Embeddings V2.
type titanEmbedResponse struct {
	Embedding []float32 `json:"embedding"`
}

// ErrInvalidEmbedding indicates an embedding with invalid dimensions or values.
var ErrInvalidEmbedding = errors.New("embedder: invalid embedding")

// BedrockEmbedder generates vector embeddings using AWS Bedrock Titan
// Embeddings V2 with bounded concurrency via semaphore.
type BedrockEmbedder struct {
	rt         *bedrockruntime.Client
	modelID    string
	dimensions int
	sem        *semaphore.Weighted
	timeout    time.Duration
	profile    *embeddinginput.Profile
}

// NewBedrockEmbedder creates an embedder from the service configuration.
func NewBedrockEmbedder(ctx context.Context, cfg *config.Config) (*BedrockEmbedder, error) {
	awsCfg, err := awsconf.Load(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("embedder: load aws config: %w", err)
	}
	rt := bedrockruntime.NewFromConfig(awsCfg, func(options *bedrockruntime.Options) {
		options.HTTPClient = evaluation.ObserveBedrockHTTP(options.HTTPClient, evaluation.EmbeddingCall)
	})
	return &BedrockEmbedder{
		rt:         rt,
		modelID:    cfg.BedrockEmbedModel,
		dimensions: cfg.EmbeddingDimensions,
		sem:        semaphore.NewWeighted(int64(cfg.EmbedConcurrency)),
		timeout:    cfg.EmbedTimeout,
		profile:    cfg.EmbeddingInputProfile,
	}, nil
}

// Embed generates a single embedding vector for the given text.
// Satisfies domain.EmbeddingProvider.
func (e *BedrockEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := e.sem.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("embedder: acquire semaphore: %w", err)
	}
	defer e.sem.Release(1)
	// The timeout bounds the model call, not the wait for a concurrency slot.
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	if _, err := e.profile.Check(ctx, text); err != nil {
		return nil, err
	}
	return e.embedSingle(ctx, text)
}

func (e *BedrockEmbedder) embedSingle(ctx context.Context, text string) ([]float32, error) {
	payload, err := json.Marshal(titanEmbedRequest{
		InputText:  text,
		Dimensions: e.dimensions,
		Normalize:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("embedder: marshal request: %w", err)
	}
	out, err := e.rt.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(e.modelID),
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
		Body:        payload,
	})
	if err != nil {
		cause := err
		// The answer of a credential service does not describe the input.
		if e.profile != nil && !errors.Is(err, domain.ErrCredentialsUnavailable) {
			cause = bedrockEmbeddingError(err)
		}
		// The input profile can replace the provider's error, so the original decides.
		switch {
		case llm.BedrockRejected(err):
			cause = domain.RejectedEmbedding(cause)
		case llm.BedrockFailed(err):
			cause = domain.ModelFailed(cause)
		}
		return nil, fmt.Errorf("embedder: invoke model: %w", cause)
	}
	var resp titanEmbedResponse
	if err := json.Unmarshal(out.Body, &resp); err != nil {
		return nil, fmt.Errorf("embedder: unmarshal response: %w", domain.ModelFailed(err))
	}
	if len(resp.Embedding) != e.dimensions {
		err := fmt.Errorf("%w: got %d dimensions, want %d", ErrInvalidEmbedding, len(resp.Embedding), e.dimensions)
		// Another length is a wrong EMBEDDING_DIMENSIONS; no vector at all is no usable answer.
		if len(resp.Embedding) == 0 {
			err = domain.ModelFailed(err)
		}
		return nil, err
	}
	for _, value := range resp.Embedding {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, domain.ModelFailed(fmt.Errorf("%w: non-finite value", ErrInvalidEmbedding))
		}
	}
	slog.DebugContext(ctx, "generated embedding", "dimensions", len(resp.Embedding), "characters", len(text))
	return resp.Embedding, nil
}

func bedrockEmbeddingError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDeniedException":
			return domain.ErrEmbeddingDenied
		case "ValidationException":
			message := strings.TrimPrefix(apiErr.ErrorMessage(), "400 Bad Request: ")
			if strings.HasPrefix(message, "Too many input tokens.") || message == "Input is too long for requested model." {
				return domain.ErrEmbeddingModelLimit
			}
		}
	}
	return err
}
