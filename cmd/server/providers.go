package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	s3store "github.com/Victoroide/quarry-rag/internal/store/s3"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

func newEmbeddingProvider(ctx context.Context, cfg *config.Config) (domain.EmbeddingProvider, error) {
	if cfg.EmbeddingProvider == "openai" {
		return embedder.NewOpenAIEmbedder(cfg)
	}
	return embedder.NewBedrockEmbedder(ctx, cfg)
}

// newReranker returns nil when reranking is not configured or offline mode is on.
func newReranker(ctx context.Context, cfg *config.Config) (retriever.Reranker, error) {
	switch {
	case cfg.FakeMode:
		return nil, nil
	case cfg.RerankBaseURL != "":
		return retriever.NewHTTPReranker(cfg)
	case cfg.RerankModelARN != "":
		return retriever.NewBedrockReranker(ctx, cfg)
	default:
		return nil, nil
	}
}

// startRerankSeries creates each series of the reranking counter when reranking is
// configured, because Prometheus sees no increase in the first sample of a series.
func startRerankSeries(service *metrics.Service, reranker retriever.Reranker) {
	if reranker == nil {
		return
	}
	service.Rerank.WithLabelValues("reranked", "")
	for _, cause := range retriever.RerankCauses() {
		service.Rerank.WithLabelValues("fallback", cause)
	}
}

func newSynthesisProvider(ctx context.Context, cfg *config.Config) (*llm.Ambassador, error) {
	if err := llm.ValidateSynthesisProfile(cfg); err != nil {
		return nil, err
	}
	amb := llm.NewAmbassador(cfg)
	if cfg.LLMProvider == "openai" {
		client, err := llm.NewOpenAIClient(cfg)
		if err != nil {
			return nil, err
		}
		amb.SetGenerator(tracing.WrapGenerator(client, "openai"))
		amb.SetContextWindows(client)
	} else {
		client, err := llm.NewClient(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if err := client.VerifySynthesisDeployment(ctx, cfg); err != nil {
			return nil, err
		}
		llm.LogSynthesisSampling(ctx, slog.Default(), cfg)
		amb.SetClient(tracing.WrapConverser(client, "aws.bedrock", cfg.BedrockFallbackModel))
	}
	return amb, nil
}

// openFileStore initializes the configured S3 client and verifies bucket
// access. A broken client setup or inaccessible bucket stops startup; transient
// verification failures log a warning while keeping the initialized client.
func openFileStore(ctx context.Context, logger *slog.Logger, cfg *config.Config) (*s3store.Client, error) {
	if cfg.S3Bucket == "" {
		logger.Warn("S3_BUCKET is not set; original files are not stored")
		return nil, nil
	}
	s3Ctx, s3Cancel := context.WithTimeout(ctx, 10*time.Second)
	defer s3Cancel()
	s3c, err := s3store.New(s3Ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := s3c.Verify(s3Ctx); err != nil {
		if errors.Is(err, s3store.ErrBucketUnavailable) {
			return nil, err
		}
		logger.WarnContext(s3Ctx, "S3 bucket verification failed", "error", tracing.ErrorForTelemetry(s3Ctx, err))
	}
	return s3c, nil
}
