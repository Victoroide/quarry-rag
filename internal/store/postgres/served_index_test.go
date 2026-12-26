package postgres

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestCompareServedIndex(t *testing.T) {
	configured := domain.EmbeddingProfile{Provider: "openai", Model: "bge-m3", Dimensions: 1024, Metric: "cosine"}
	other := configured
	other.Model = "another"
	text := configured
	text.ExtractionChunkVersion = "older"
	legacy := VectorState{Active: "legacy", LegacyStore: "postgres", LegacyTarget: "chunk_vectors"}
	second := func(p domain.EmbeddingProfile) *Generation {
		return &Generation{Name: "second", Store: "postgres", Target: "chunk_vectors_second", Profile: p}
	}
	for name, tc := range map[string]struct {
		state                         VectorState
		registered                    *Generation
		hash, generation, store, name string
		want                          error
	}{
		"before the first start": {VectorState{Active: "legacy"}, nil, "", "legacy", "postgres", "chunk_vectors", nil},
		"the first index":        {legacy, nil, "", "legacy", "postgres", "chunk_vectors", nil},
		"another store":          {legacy, nil, "", "legacy", "pinecone", "index", ErrGenerationDrift},
		"after a reindex":        {VectorState{Active: "second"}, nil, "h", "legacy", "postgres", "chunk_vectors", domain.ErrGenerationMismatch},
		"the new index":          {VectorState{Active: "second"}, second(configured), "h", "second", "postgres", "chunk_vectors_second", nil},
		"other text settings":    {VectorState{Active: "second"}, second(text), "h", "second", "postgres", "chunk_vectors_second", nil},
		"another model":          {VectorState{Active: "second"}, second(other), "h", "second", "postgres", "chunk_vectors_second", ErrGenerationDrift},
	} {
		t.Run(name, func(t *testing.T) {
			err := compareServedIndex(tc.state, tc.registered, tc.hash, tc.generation, tc.store, tc.name, configured)
			require.ErrorIs(t, err, tc.want)
		})
	}
}
