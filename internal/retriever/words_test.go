package retriever

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/stretchr/testify/require"
)

// joinStore gives the vector hits of a filter and records what it was asked for.
type joinStore struct {
	domain.VectorStore
	hits   func(filter domain.VectorFilter) []domain.ScoredChunk
	err    error
	limits []int
}

func (s *joinStore) QueryFiltered(_ context.Context, _ []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error) {
	s.limits = append(s.limits, topK)
	hits := s.hits(filter)
	return hits[:min(len(hits), topK)], s.err
}

// joinWords gives the word hits of a query and records it.
type joinWords struct {
	hits   func(query domain.WordQuery) []domain.ScoredChunk
	status domain.WordSearchStatus
	asked  []domain.WordQuery
	ended  chan error // With it a search goes on until its context ends.
}

func (w *joinWords) QueryWords(ctx context.Context, query domain.WordQuery) ([]domain.ScoredChunk, domain.WordSearchStatus, error) {
	w.asked = append(w.asked, query)
	if w.ended != nil {
		<-ctx.Done()
		w.ended <- ctx.Err()
		return nil, domain.WordSearchCanceled, ctx.Err()
	}
	if w.status != domain.WordSearchOK {
		return nil, w.status, errors.New("no words")
	}
	return w.hits(query), w.status, nil
}

// hit gives a chunk an ID of 32 hexadecimal digits that holds its name.
func hit(name, document string, score float64) domain.ScoredChunk {
	id := fmt.Sprintf("%x", name)
	id = strings.Repeat("0", 32-len(id)) + id
	return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(document)}, Score: score}
}

// hitIDs returns the names of the chunks.
func hitIDs(chunks []domain.ScoredChunk) (names []string) {
	for _, chunk := range chunks {
		name, err := hex.DecodeString(string(chunk.Chunk.ID))
		if err != nil {
			panic(err)
		}
		names = append(names, strings.TrimLeft(string(name), "\x00"))
	}
	return names
}

func passVisible(_ context.Context, chunks []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	return chunks, nil
}

func TestWordsJoinTheVectorsByTheirPlaces(t *testing.T) {
	vectors := []domain.ScoredChunk{hit("a", "1", 0.9), hit("b", "1", 0.8), hit("c", "2", 0.7), hit("d", "2", 0.6)}
	found := []domain.ScoredChunk{hit("e", "3", 0.2), hit("c", "2", 0.7), hit("a", "1", 0.9)}
	store := &joinStore{hits: func(domain.VectorFilter) []domain.ScoredChunk { return vectors }}
	words := &joinWords{status: domain.WordSearchOK, hits: func(domain.WordQuery) []domain.ScoredChunk { return found }}
	ret := NewRetriever(store, nil, 0.3, 4, WithWordSearch(words))

	for name, visible := range map[string]func(context.Context, []domain.ScoredChunk) ([]domain.ScoredChunk, error){"unchecked": nil, "checked": passVisible} {
		result, err := ret.ForQuestion("code E-12").RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeGlobal, "", 4, domain.VectorFilter{Collection: "x"}, visible)
		require.NoError(t, err)
		// a: 1/61+1/63, c: 1/63+1/62, then e and b with 1/61 and 1/62.
		require.Equal(t, []string{"a", "c", "e", "b"}, hitIDs(result.Chunks), name)
		require.Equal(t, [][]string{{"vector", "words"}, {"vector", "words"}, {"words"}, {"vector"}},
			[][]string{result.Chunks[0].MatchedBy, result.Chunks[1].MatchedBy, result.Chunks[2].MatchedBy, result.Chunks[3].MatchedBy})
		require.InDelta(t, 0.2, result.Chunks[2].Score, 1e-9, "the score stays the similarity")
	}
	require.Equal(t, domain.WordQuery{Question: "code E-12", Embedding: []float32{1}, Limit: 50, Filter: domain.VectorFilter{Collection: "x"}}, words.asked[0])
	require.Equal(t, []int{50, 50}, store.limits, "both lists are long enough to meet")
	require.Nil(t, vectors[0].MatchedBy, "the hits of the store stay as they are")
}

func TestASearchWithoutWordsStaysAsItWas(t *testing.T) {
	vectors := []domain.ScoredChunk{hit("a", "1", 0.9), hit("b", "1", 0.8), hit("c", "2", 0.7)}
	for name, test := range map[string]struct {
		change func(ret *Retriever) *Retriever
		status domain.WordSearchStatus
		filter domain.VectorFilter
		asked  int
		limit  int
	}{
		"no question":  {change: func(ret *Retriever) *Retriever { return ret }, status: domain.WordSearchOK, limit: 2},
		"no searcher":  {change: func(ret *Retriever) *Retriever { ret.words = nil; return ret.ForQuestion("q") }, status: domain.WordSearchOK, limit: 2},
		"too broad":    {change: func(ret *Retriever) *Retriever { return ret.ForQuestion("q") }, status: domain.WordSearchTooBroad, asked: 1, limit: 50},
		"out of time":  {change: func(ret *Retriever) *Retriever { return ret.ForQuestion("q") }, status: domain.WordSearchTimeout, asked: 1, limit: 50},
		"not complete": {change: func(ret *Retriever) *Retriever { return ret.ForQuestion("q") }, status: domain.WordSearchIncomplete, asked: 1, limit: 50},
	} {
		store := &joinStore{hits: func(domain.VectorFilter) []domain.ScoredChunk { return vectors }}
		words := &joinWords{status: test.status, hits: func(domain.WordQuery) []domain.ScoredChunk { return []domain.ScoredChunk{hit("z", "9", 0.1)} }}
		ret := test.change(NewRetriever(store, nil, 0.3, 2, WithWordSearch(words)))
		result, err := ret.RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeGlobal, "", 2, test.filter)
		require.NoError(t, err, name)
		require.Equal(t, vectors[:2], result.Chunks, name)
		require.Len(t, words.asked, test.asked, name)
		require.Equal(t, []int{test.limit}, store.limits, name)
	}
}

func TestASearchThatFindsNoWordsTookPart(t *testing.T) {
	store := &joinStore{hits: func(domain.VectorFilter) []domain.ScoredChunk {
		return []domain.ScoredChunk{hit("a", "1", 0.9), hit("b", "1", 0.8)}
	}}
	ret := NewRetriever(store, nil, 0.3, 5, WithWordSearch(&joinWords{status: domain.WordSearchNoMatch})).ForQuestion("q")
	result, err := ret.RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeGlobal, "", 5, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, hitIDs(result.Chunks))
	for _, chunk := range result.Chunks {
		require.Equal(t, []string{"vector"}, chunk.MatchedBy)
	}
}

func TestGrantsHaveNoWordSearch(t *testing.T) {
	words := &joinWords{status: domain.WordSearchOK}
	ret := NewRetriever(&joinStore{}, nil, 0.3, 2, WithWordSearch(words)).ForQuestion("q")
	hits := []domain.ScoredChunk{hit("a", "1", 0.9)}
	require.Equal(t, hits, ret.JoinWords(t.Context(), hits, []float32{1}, domain.VectorFilter{Authorized: &domain.AuthorizedScope{}}))
	require.Empty(t, words.asked)
}

// TestTheRoutedDocumentIsSearchedByTheWordsOfTheScope has a document that is too short for a
// local answer, so the scope fills it up. Its chunks come first.
func TestTheRoutedDocumentIsSearchedByTheWordsOfTheScope(t *testing.T) {
	store := &joinStore{hits: func(filter domain.VectorFilter) []domain.ScoredChunk {
		if len(filter.DocumentIDs) == 1 {
			return []domain.ScoredChunk{hit("a", "1", 0.9)}
		}
		return []domain.ScoredChunk{hit("a", "1", 0.9), hit("c", "2", 0.8), hit("d", "2", 0.7)}
	}}
	words := &joinWords{status: domain.WordSearchOK, hits: func(query domain.WordQuery) []domain.ScoredChunk {
		if query.Document != "" {
			return []domain.ScoredChunk{hit("b", "1", 0.3)}
		}
		return []domain.ScoredChunk{hit("e", "3", 0.2), hit("d", "2", 0.7)}
	}}
	ret := NewRetriever(store, nil, 0.3, 5, WithWordSearch(words)).ForQuestion("q")
	scope := domain.VectorFilter{Collection: "x"}
	result, err := ret.RetrieveWithVisibility(t.Context(), []float32{1}, RetrievalModeLocal, "1", 5, scope, passVisible)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "d", "e", "c"}, hitIDs(result.Chunks))
	require.Len(t, words.asked, 2)
	require.Equal(t, "1", words.asked[0].Document)
	require.Empty(t, words.asked[1].Document)
	for _, asked := range words.asked {
		require.Equal(t, scope, asked.Filter, "the scope of the request decides which words are rare")
	}
}

func TestAFailedVectorSearchEndsTheSearchForWords(t *testing.T) {
	store := &joinStore{hits: func(domain.VectorFilter) []domain.ScoredChunk { return nil }, err: errors.New("no vectors")}
	words := &joinWords{ended: make(chan error, 1)}
	ret := NewRetriever(store, nil, 0.3, 5, WithWordSearch(words)).ForQuestion("q")
	_, err := ret.RetrieveWithEmbedding(t.Context(), []float32{1}, RetrievalModeGlobal, "", 5, domain.VectorFilter{})
	require.ErrorContains(t, err, "no vectors")
	select {
	case ended := <-words.ended:
		require.ErrorIs(t, ended, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the search for words goes on")
	}
}

func TestJoinedHitsWithEqualSumsFollowTheVectors(t *testing.T) {
	var vectors, words []domain.ScoredChunk
	for i := range 60 {
		vectors = append(vectors, hit(fmt.Sprintf("v%02d", i), "1", 1-float64(i)/100))
		words = append(words, hit(fmt.Sprintf("w%02d", i), "1", 0.1))
	}
	joined := joinHits(vectors, wordHits{chunks: words, found: true})
	require.Len(t, joined, 120)
	require.Equal(t, []string{"v00", "w00", "v01", "w01"}, hitIDs(joined[:4]))
	require.Equal(t, vectors, joinHits(vectors, wordHits{}))
}

// panickingWords stands for a fault in the search for words.
type panickingWords struct{}

func (panickingWords) QueryWords(context.Context, domain.WordQuery) ([]domain.ScoredChunk, domain.WordSearchStatus, error) {
	panic("a fault")
}

func TestAPanicInTheSearchForWordsLeavesTheVectors(t *testing.T) {
	vectors := []domain.ScoredChunk{hit("a", "1", 0.9), hit("b", "1", 0.8)}
	store := &joinStore{hits: func(domain.VectorFilter) []domain.ScoredChunk { return vectors }}
	ret := NewRetriever(store, nil, 0.3, 5, WithWordSearch(panickingWords{})).ForQuestion("q")
	service := metrics.NewService(nil)
	ctx := metrics.WithService(t.Context(), service)
	result, err := ret.RetrieveWithEmbedding(ctx, []float32{1}, RetrievalModeGlobal, "", 5, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, vectors, result.Chunks)
	var out strings.Builder
	require.NoError(t, service.Registry.WriteText(&out))
	require.Contains(t, out.String(), `quarry_word_search_total{status="error"} 1`)
}
