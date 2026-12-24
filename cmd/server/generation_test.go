package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

type recordingVectorPin struct {
	target string
	host   string
	err    error
	// recordedText is what a pin reports that accepted other text settings.
	recordedText string
}

func (p *recordingVectorPin) RecordedTextVersion() string { return p.recordedText }

func (p *recordingVectorPin) PinVectorGeneration(_ context.Context, _, _, target, host string, _ domain.EmbeddingProfile) error {
	p.target, p.host = target, host
	return p.err
}

func TestFailedFirstPineconeOpenDoesNotBindLegacyTarget(t *testing.T) {
	cfg := &config.Config{VectorStore: "pinecone", PineconeIndexName: "typo"}
	pin := &recordingVectorPin{}
	missing := errors.New("index not found")
	open := func(_ context.Context, cfg *config.Config) (*pcstore.Client, error) {
		if cfg.PineconeIndexName == "typo" {
			return nil, missing
		}
		return pcstore.NewClientForIndex(pcstore.NewMemoryIndex(4), cfg, "quarry-host"), nil
	}

	_, err := openPineconeVectors(t.Context(), cfg, pin, open)
	require.ErrorIs(t, err, missing)
	require.Empty(t, pin.target)

	cfg.PineconeIndexName = "quarry"
	client, err := openPineconeVectors(t.Context(), cfg, pin, open)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.Equal(t, "quarry", pin.target)
	require.Equal(t, "quarry-host", pin.host)
}

// refusedPin opens Pinecone with a pin that refuses cfg, because its profile
// differs from the recorded one. A nil profile is one that the login may not read.
func refusedPin(t *testing.T, cfg *config.Config, recorded *domain.EmbeddingProfile) error {
	t.Helper()
	cfg.VectorStore, cfg.PineconeIndexName, cfg.VectorGeneration = "pinecone", "quarry", "g2"
	pin := &recordingVectorPin{err: &pgstore.GenerationProfileError{Generation: "g2", Recorded: "recorded-hash", Configured: "configured-hash", Profile: recorded}}
	open := func(_ context.Context, cfg *config.Config) (*pcstore.Client, error) {
		return pcstore.NewClientForIndex(pcstore.NewMemoryIndex(4), cfg, "quarry-host"), nil
	}
	_, err := openPineconeVectors(t.Context(), cfg, pin, open)
	require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
	require.ErrorAs(t, err, new(*pgstore.GenerationProfileError), "the start reports it as a vector generation, not as Pinecone")
	return err
}

func requireRefusal(t *testing.T, err error, full, safe string) {
	t.Helper()
	require.EqualError(t, err, "vector generation: "+full)
	grants := tracing.WithRedactIdentifiers(t.Context(), true)
	require.EqualError(t, fatalErrorForTelemetry(grants, fatalVectorGeneration, err), "startup: vector generation: "+safe)
}

func TestRecordedProfileRefusalNamesTheDifference(t *testing.T) {
	const start, end = `the settings differ from the profile recorded for generation "g2": `, `. Configure the recorded values, or reindex to change them`
	openAI := func() *config.Config {
		return &config.Config{EmbeddingProvider: "openai", OpenAIEmbeddingModel: "m1", EmbeddingModelRevision: "r1", EmbeddingDimensions: 4,
			BedrockEmbedModel:      "amazon.titan-embed-text-v2:0", // the default of the setting
			ExtractionChunkVersion: "v1", ChunkTokenSize: 512}
	}
	titan := func() *config.Config {
		return &config.Config{EmbeddingProvider: "bedrock", BedrockEmbedModel: "amazon.titan-embed-text-v2:0", EmbeddingDimensions: 4}
	}
	for _, tc := range []struct {
		name       string
		cfg        *config.Config
		recorded   func(*domain.EmbeddingProfile)
		full, safe string
	}{
		{"model", openAI(), func(p *domain.EmbeddingProfile) { p.Model = "m0" },
			`OPENAI_EMBEDDING_MODEL (recorded "m0", configured "m1")`, `OPENAI_EMBEDDING_MODEL`},
		{"revision", openAI(), func(p *domain.EmbeddingProfile) { p.ModelRevision = "r0" },
			`EMBEDDING_MODEL_REVISION (recorded "r0", configured "r1")`, `EMBEDDING_MODEL_REVISION`},
		{"length and text", openAI(), func(p *domain.EmbeddingProfile) { p.Dimensions, p.ExtractionChunkVersion = 8, "v0" },
			`EMBEDDING_DIMENSIONS (recorded "8", configured "4")`, `EMBEDDING_DIMENSIONS`},
		{"three settings", openAI(), func(p *domain.EmbeddingProfile) { p.Provider, p.Model, p.ModelRevision = "bedrock", "m0", "r0" },
			`EMBEDDING_PROVIDER (recorded "bedrock", configured "openai"), BEDROCK_EMBED_MODEL (recorded "m0", configured "amazon.titan-embed-text-v2:0") and EMBEDDING_MODEL_REVISION (recorded "r0", configured "r1")`,
			`EMBEDDING_PROVIDER, BEDROCK_EMBED_MODEL and EMBEDDING_MODEL_REVISION`},
		{"provider with its default model", openAI(), func(p *domain.EmbeddingProfile) {
			p.Provider, p.Model, p.ModelRevision = "bedrock", "amazon.titan-embed-text-v2:0", "amazon.titan-embed-text-v2:0"
		},
			`EMBEDDING_PROVIDER (recorded "bedrock", configured "openai")`, `EMBEDDING_PROVIDER`},
		{"provider with an own revision", titan(), func(p *domain.EmbeddingProfile) { p.Provider, p.Model, p.ModelRevision = "openai", "m0", "r0" },
			`EMBEDDING_PROVIDER (recorded "openai", configured "bedrock"), OPENAI_EMBEDDING_MODEL (recorded "m0", configured "") and EMBEDDING_MODEL_REVISION (recorded "r0", configured "")`,
			`EMBEDDING_PROVIDER, OPENAI_EMBEDDING_MODEL and EMBEDDING_MODEL_REVISION`},
		{"revision with the name of the model", &config.Config{EmbeddingProvider: "openai", OpenAIEmbeddingModel: "m1", EmbeddingModelRevision: "m1"},
			func(p *domain.EmbeddingProfile) { p.Model, p.ModelRevision = "m0", "m0" },
			`OPENAI_EMBEDDING_MODEL (recorded "m0", configured "m1") and EMBEDDING_MODEL_REVISION (recorded "m0", configured "m1")`,
			`OPENAI_EMBEDDING_MODEL and EMBEDDING_MODEL_REVISION`},
		// The revision of a versioned Bedrock model is its ID and no setting.
		{"Bedrock model", titan(), func(p *domain.EmbeddingProfile) {
			p.Model, p.ModelRevision = "amazon.titan-embed-text-v1:0", "amazon.titan-embed-text-v1:0"
		},
			`BEDROCK_EMBED_MODEL (recorded "amazon.titan-embed-text-v1:0", configured "amazon.titan-embed-text-v2:0")`, `BEDROCK_EMBED_MODEL`},
		{"Bedrock revision", titan(), func(p *domain.EmbeddingProfile) { p.ModelRevision = "r0" },
			`EMBEDDING_MODEL_REVISION (recorded "r0", configured "amazon.titan-embed-text-v2:0")`, `EMBEDDING_MODEL_REVISION`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := tc.cfg.EmbeddingSettings()
			tc.recorded(&recorded)
			requireRefusal(t, refusedPin(t, tc.cfg, &recorded), start+tc.full+end, start+tc.safe+end)
		})
	}
}

func TestUnreadableProfileRefusalNamesTheGrant(t *testing.T) {
	const text = `the settings differ from the profile recorded for generation "g2". It covers EMBEDDING_PROVIDER, the embedding model, EMBEDDING_MODEL_REVISION, EMBEDDING_DIMENSIONS, EMBEDDING_INPUT_PROFILE, EXTRACTION_CHUNK_VERSION, CHUNK_TOKEN_SIZE, CHUNK_OVERLAP, OCR_PROVIDER, DOC_STORIES and DOCX_STORIES. The database login may not read the profile. If only text settings such as CHUNK_TOKEN_SIZE changed, grant it SELECT (name, profile) on vector_generations`
	requireRefusal(t, refusedPin(t, &config.Config{}, nil), text, text)
}

func TestStartLogsOtherTextSettingsOnce(t *testing.T) {
	cfg := &config.Config{VectorStore: "postgres", EmbeddingProvider: "openai", ExtractionChunkVersion: "v1", ChunkTokenSize: 256, ChunkOverlap: 32, OCRProvider: "none"}
	for name, recorded := range map[string]string{"other settings": "v1/size=512/overlap=64/ocr=none/doc=0/docx=7", "recorded settings": ""} {
		t.Run(name, func(t *testing.T) {
			var buf syncBuffer
			testutil.SetDefaultLogger(t, newJSONLogger(&buf, slog.LevelInfo))
			require.NoError(t, pinVectorGeneration(t.Context(), cfg, &recordingVectorPin{recordedText: recorded}, ""))
			if recorded == "" {
				require.Empty(t, buf.String())
				return
			}
			var line map[string]any
			require.NoError(t, json.Unmarshal([]byte(buf.String()), &line), "one line")
			delete(line, "time")
			require.Equal(t, map[string]any{
				"level":      "INFO",
				"msg":        "the text settings differ from the recorded profile; they apply to new uploads, and stored documents keep their chunks",
				"recorded":   recorded,
				"configured": "v1/size=256/overlap=32/ocr=none/doc=0/docx=0",
			}, line)
		})
	}
}
