package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

type servingVectorPinner interface {
	PinVectorGeneration(context.Context, string, string, string, string, domain.EmbeddingProfile) error
	RecordedTextVersion() string
}

// pinVectorGeneration checks the opened target before admitting any work.
func pinVectorGeneration(ctx context.Context, cfg *config.Config, pg servingVectorPinner, host string) error {
	generation := cfg.ActiveVectorGeneration()
	store, target := cfg.VectorTarget()
	settings := cfg.EmbeddingSettings()
	if err := pg.PinVectorGeneration(ctx, generation, store, target, host, settings); err != nil {
		var differs *pgstore.GenerationProfileError
		if errors.As(err, &differs) {
			return nameProfileSettings(cfg, generation, differs.Profile, err)
		}
		return fmt.Errorf("vector generation %q: %w", generation, err)
	}
	if recorded := pg.RecordedTextVersion(); recorded != "" {
		slog.InfoContext(ctx, "the text settings differ from the recorded profile; they apply to new uploads, and stored documents keep their chunks",
			"recorded", recorded, "configured", settings.ExtractionChunkVersion)
	}
	return nil
}

// nameProfileSettings names the settings that make the vectors of the recorded
// profile unusable. A login that may not read the profile gets a list of all that
// it covers, and the right that would allow other text settings.
func nameProfileSettings(cfg *config.Config, generation string, recorded *domain.EmbeddingProfile, err error) error {
	text := fmt.Sprintf("the settings differ from the profile recorded for generation %q", generation)
	if recorded == nil {
		text += ". It covers EMBEDDING_PROVIDER, the embedding model, EMBEDDING_MODEL_REVISION, EMBEDDING_DIMENSIONS, EMBEDDING_INPUT_PROFILE, EXTRACTION_CHUNK_VERSION, CHUNK_TOKEN_SIZE, CHUNK_OVERLAP, OCR_PROVIDER, DOC_STORIES and DOCX_STORIES. The database login may not read the profile. If only text settings such as CHUNK_TOKEN_SIZE changed, grant it SELECT (name, profile) on vector_generations"
		return &config.Error{Safe: text, Full: "vector generation: " + text, Err: err}
	}
	// Each provider has a model setting of its own. The advice is to configure the
	// recorded values, so the one of the recorded provider counts.
	model, configuredModel := "OPENAI_EMBEDDING_MODEL", cfg.OpenAIEmbeddingModel
	if recorded.Provider == domain.EmbeddingProviderBedrock {
		model, configuredModel = "BEDROCK_EMBED_MODEL", cfg.BedrockEmbedModel
	}
	// The revision of a versioned Bedrock model comes from its ID, not from a
	// setting. It counts only if it still differs with the recorded model.
	adopted := *cfg
	adopted.EmbeddingProvider, adopted.OpenAIEmbeddingModel, adopted.BedrockEmbedModel = recorded.Provider, recorded.Model, recorded.Model
	var names, values []string
	differ := func(setting, recorded, configured string) {
		if recorded != configured {
			names = append(names, setting)
			values = append(values, fmt.Sprintf("%s (recorded %q, configured %q)", setting, recorded, configured))
		}
	}
	differ("EMBEDDING_PROVIDER", recorded.Provider, cfg.EmbeddingProvider)
	differ(model, recorded.Model, configuredModel)
	differ("EMBEDDING_MODEL_REVISION", recorded.ModelRevision, adopted.EmbeddingSettings().ModelRevision)
	differ("EMBEDDING_DIMENSIONS", strconv.Itoa(recorded.Dimensions), strconv.Itoa(cfg.EmbeddingDimensions))
	const advice = ". Configure the recorded values, or reindex to change them"
	return &config.Error{Safe: text + ": " + enumerate(names) + advice, Full: "vector generation: " + text + ": " + enumerate(values) + advice, Err: err}
}

// enumerate joins items as in a sentence.
func enumerate(items []string) string {
	last := len(items) - 1
	if last < 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:last], ", ") + " and " + items[last]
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
	options := []pgstore.VectorOption{pgstore.WithExactScopeMax(cfg.PGVectorExactScopeMax)}
	if cfg.KeywordSearch {
		options = append(options, pgstore.WithChunkWords())
	}
	if generation == domain.LegacyGeneration {
		store, err := pgstore.NewVectorStore(ctx, pg, cfg.EmbeddingDimensions, options...)
		if err != nil {
			return nil, nameDimensionSetting(err)
		}
		return store, checkWordWriter(ctx, store)
	}
	if cfg.KeywordSearch {
		// Opening an index makes nothing, and one from before the setting has no words.
		words, wordsErr := pg.ChunkWords(generation)
		if wordsErr != nil {
			return nil, wordsErr
		}
		if createErr := words.Create(ctx); createErr != nil {
			return nil, createErr
		}
	}
	store, err := pgstore.OpenGenerationVectorStore(ctx, pg, cfg.EmbeddingDimensions, generation, options...)
	if err != nil {
		return nil, nameDimensionSetting(err)
	}
	if writerErr := checkWordWriter(ctx, store); writerErr != nil {
		return nil, writerErr
	}
	if indexErr := store.EnsureExactScopeIndexes(ctx); indexErr != nil {
		return nil, indexErr
	}
	store.RouteCompletion()
	return store, nil
}

// nameWriter tells whether the login may store the names of documents.
type nameWriter interface {
	CheckNameWriter(ctx context.Context) error
}

// checkNameWriter ends the start of a server that is to put names into vectors with a login that
// cannot store them. Otherwise each of its uploads would fail.
func checkNameWriter(ctx context.Context, cfg *config.Config, store nameWriter) error {
	if cfg.EmbeddingContext != config.EmbeddingContextName {
		return nil
	}
	return store.CheckNameWriter(ctx)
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
