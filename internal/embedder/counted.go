package embedder

import (
	"context"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
)

// NewSingleAttempt creates the configured embedder for a command that limits its
// calls. Each call sends one request, so a failed transport attempt counts too.
func NewSingleAttempt(ctx context.Context, cfg *config.Config) (domain.EmbeddingProvider, error) {
	if cfg.EmbeddingProvider == domain.EmbeddingProviderOpenAI {
		return NewOpenAIEmbedder(cfg)
	}
	single := *cfg
	single.AWSMaxAttempts = 1
	return NewBedrockEmbedder(ctx, &single)
}
