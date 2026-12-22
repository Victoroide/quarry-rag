package main

import (
	"context"
	"log/slog"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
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
