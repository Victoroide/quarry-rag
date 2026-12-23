package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

type servingVectorPinner interface {
	PinVectorGeneration(context.Context, string, string, string, string, domain.EmbeddingProfile) error
}

// pinVectorGeneration checks the opened target before admitting any work.
func pinVectorGeneration(ctx context.Context, cfg *config.Config, pg servingVectorPinner, host string) error {
	generation := cfg.ActiveVectorGeneration()
	store, target := cfg.VectorTarget()
	if err := pg.PinVectorGeneration(ctx, generation, store, target, host, cfg.EmbeddingSettings()); err != nil {
		if errors.As(err, new(*pgstore.GenerationProfileError)) {
			return nameProfileSettings(generation, err)
		}
		return fmt.Errorf("vector generation %q: %w", generation, err)
	}
	return nil
}

// nameProfileSettings lists the settings of a recorded profile. The message cannot
// say which one differs, because the serving login may read only the hash.
func nameProfileSettings(generation string, err error) error {
	text := fmt.Sprintf("the settings differ from the profile recorded for generation %q. It covers EMBEDDING_PROVIDER, the embedding model, EMBEDDING_MODEL_REVISION, EMBEDDING_DIMENSIONS, EMBEDDING_INPUT_PROFILE, EXTRACTION_CHUNK_VERSION, CHUNK_TOKEN_SIZE, CHUNK_OVERLAP, OCR_PROVIDER, DOC_STORIES and DOCX_STORIES",
		generation)
	return &config.Error{Safe: text, Full: "vector generation: " + text, Err: err}
}

func openPineconeVectors(ctx context.Context, cfg *config.Config, pg servingVectorPinner, open func(context.Context, *config.Config) (*pcstore.Client, error)) (*pcstore.Client, error) {
	client, err := open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err = pinVectorGeneration(ctx, cfg, pg, client.Host()); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// newPostgresVectors opens the vector table of the configured generation.
func newPostgresVectors(ctx context.Context, cfg *config.Config, pg *pgstore.Client) (*pgstore.VectorStore, error) {
	generation := cfg.ActiveVectorGeneration()
	exactScope := pgstore.WithExactScopeMax(cfg.PGVectorExactScopeMax)
	if generation == domain.LegacyGeneration {
		store, err := pgstore.NewVectorStore(ctx, pg, cfg.EmbeddingDimensions, exactScope)
		return store, nameDimensionSetting(err)
	}
	store, err := pgstore.OpenGenerationVectorStore(ctx, pg, cfg.EmbeddingDimensions, generation, exactScope)
	if err != nil {
		return nil, nameDimensionSetting(err)
	}
	if indexErr := store.EnsureExactScopeIndexes(ctx); indexErr != nil {
		return nil, indexErr
	}
	store.RouteCompletion()
	return store, nil
}

// nameDimensionSetting adds the setting to a mismatch between the configured
// size and the stored vectors. Both sizes are safe to show in grants mode.
func nameDimensionSetting(err error) error {
	var mismatch *pgstore.VectorDimensionError
	if !errors.As(err, &mismatch) {
		return err
	}
	advice := fmt.Sprintf("EMBEDDING_DIMENSIONS is %d, but the vectors in this database have %d dimensions; set EMBEDDING_DIMENSIONS=%d, or reindex to change the size",
		mismatch.Configured, mismatch.Stored, mismatch.Stored)
	return &config.Error{Safe: advice, Full: "embedding dimension mismatch: " + advice, Err: err}
}
