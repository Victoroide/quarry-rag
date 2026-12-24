package domain_test

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestStoredChunkIDIsTheOneOfTheChunker(t *testing.T) {
	chunks, err := chunker.NewChunker(40, 0).ChunkForEmbedding(t.Context(), "10000000-0000-4000-8000-000000000001", "The valve KX-200 is at the inlet.", nil)
	require.NoError(t, err)
	require.NotEmpty(t, chunks)
	require.Equal(t, chunks[0].ID, domain.StoredChunkID(chunks[0].ID))

	const stored = domain.ChunkID("aaaaaaaa111142228333444444444444")
	for _, spelling := range []domain.ChunkID{stored, "AAAAAAAA111142228333444444444444", "aaaaaaaa-1111-4222-8333-444444444444", "AAAAAAAA-1111-4222-8333-444444444444"} {
		require.Equal(t, stored, domain.StoredChunkID(spelling))
	}
	for _, other := range []domain.ChunkID{"", "code", "aaaaaaaa11114222833344444444444"} {
		require.Equal(t, other, domain.StoredChunkID(other))
	}
}
