package retriever

import (
	"context"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// metadataStore declares whether it applies conditions and keeps what it receives.
type metadataStore struct {
	*scopeCounter
	capable  bool
	received []domain.VectorFilter
}

func (s *metadataStore) SupportsMetadataFilter() bool { return s.capable }

func (s *metadataStore) QueryFiltered(_ context.Context, _ []float32, _ int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.received = append(s.received, filter)
	return nil, nil
}

func TestMetadataConditionsNeedAStoreThatAppliesThem(t *testing.T) {
	filter := domain.VectorFilter{Collection: "team", Metadata: []domain.MetadataCondition{{Key: "year", Op: domain.MetadataEqual, Value: "2024"}}}
	verify := func(context.Context, []domain.ScoredChunk, domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
		return nil, false, nil
	}
	for name, wrap := range map[string]func(*scopeCounter) domain.VectorStore{
		"no declaration":          func(c *scopeCounter) domain.VectorStore { return refillStore{c} },
		"declared as unsupported": func(c *scopeCounter) domain.VectorStore { return &metadataStore{scopeCounter: c} },
	} {
		t.Run(name, func(t *testing.T) {
			counter, embeds := &scopeCounter{}, 0
			store := wrap(counter)
			ret := NewRetriever(store, countingEmbedder{calls: &embeds}, .7, 10)
			require.False(t, ret.SupportsMetadataFilter())
			_, err := ret.Retrieve(t.Context(), "q", RetrievalModeGlobal, 5, filter)
			require.ErrorIs(t, err, domain.ErrMetadataFilterUnsupported)
			_, _, _, err = ret.EmbedQuery(t.Context(), "q", filter, 5)
			require.ErrorIs(t, err, domain.ErrMetadataFilterUnsupported)
			_, err = ret.RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "doc", 5, filter)
			require.ErrorIs(t, err, domain.ErrMetadataFilterUnsupported)
			if _, refills := store.(domain.VisibilityRefillStore); refills {
				_, err = ret.RetrieveVisibleWithEmbedding(t.Context(), []float32{1}, RetrievalModeGlobal, "", 5, filter, 2, verify)
				require.ErrorIs(t, err, domain.ErrMetadataFilterUnsupported)
				_, err = ret.RetrieveVisibleFromProbe(t.Context(), []float32{1}, RoutedProbe{}, 5, filter, 2, verify)
				require.ErrorIs(t, err, domain.ErrMetadataFilterUnsupported)
			}
			require.Zero(t, embeds, "nothing is embedded for a search that would ignore the conditions")
			require.Zero(t, counter.searches+counter.global)
		})
	}

	t.Run("supported", func(t *testing.T) {
		store := &metadataStore{scopeCounter: &scopeCounter{}, capable: true}
		ret := NewRetriever(store, nil, .7, 10)
		require.True(t, ret.SupportsMetadataFilter())
		// The routed search and the search that tops it up both carry the conditions.
		_, err := ret.RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeLocal, "doc", 5, filter)
		require.NoError(t, err)
		routed := filter
		routed.DocumentIDs = []string{"doc"}
		require.Equal(t, []domain.VectorFilter{routed, filter}, store.received)
	})
}

// A store that ranks everything first could drop the only listed document.
func TestDocumentFilterNeedsAFilteredSearch(t *testing.T) {
	require.True(t, NewRetriever(refillStore{&scopeCounter{}}, nil, .7, 10).SupportsDocumentFilter())
	require.False(t, NewRetriever(&capableUnfilteredStore{}, nil, .7, 10).SupportsDocumentFilter())
}

// unfilteredMetadataStore declares conditions but has no search that takes them.
type unfilteredMetadataStore struct{ *capableUnfilteredStore }

func (unfilteredMetadataStore) SupportsMetadataFilter() bool { return true }

func TestADeclaredMetadataFilterNeedsAFilteredSearch(t *testing.T) {
	store := unfilteredMetadataStore{&capableUnfilteredStore{}}
	ret := NewRetriever(store, nil, .7, 10)
	require.False(t, ret.SupportsMetadataFilter())
	_, err := ret.RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeGlobal, "", 5,
		domain.VectorFilter{Metadata: []domain.MetadataCondition{{Key: "year", Op: domain.MetadataEqual, Value: "2024"}}})
	require.ErrorIs(t, err, domain.ErrMetadataFilterUnsupported)
	require.Zero(t, store.global)
}
