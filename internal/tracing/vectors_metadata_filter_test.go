package tracing_test

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

// The server wraps every vector store, so a store that applies metadata
// conditions must still say so behind the wrapper, and no other store may.
func TestWrappedStoreKeepsItsMetadataFilter(t *testing.T) {
	for name, tc := range map[string]struct {
		store domain.VectorStore
		want  bool
	}{
		"postgresql": {&pgstore.VectorStore{}, true},
		"pinecone":   {pinecone.NewDriver(&pinecone.Client{}), false},
		"memory":     {memory.NewFakeVectorStore(), false},
	} {
		t.Run(name, func(t *testing.T) {
			wrapped := tracing.WrapVectorStore(tc.store, name)
			require.NotSame(t, tc.store, wrapped)
			for _, store := range []domain.VectorStore{tc.store, wrapped} {
				require.Equal(t, tc.want, retriever.NewRetriever(store, nil, 0, 1).SupportsMetadataFilter())
			}
		})
	}
}
