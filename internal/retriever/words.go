package retriever

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
)

const (
	// joinedCandidates is how many hits the search for vectors and the one for words each
	// give when both are joined.
	joinedCandidates = 50
	// joinConstant is the usual constant of reciprocal rank fusion. The larger it is, the
	// less the first places count more than the next ones.
	joinConstant = 60
)

// WithWordSearch lets the retrievers that ForQuestion returns search for words too.
func WithWordSearch(searcher domain.WordSearcher) Option {
	return func(r *Retriever) { r.words = searcher }
}

// ForQuestion returns a retriever whose searches also look for the words of the question.
// Without WithWordSearch it is the same retriever.
func (r *Retriever) ForQuestion(question string) *Retriever {
	if r.words == nil {
		return r
	}
	searching := *r
	searching.question = question
	return &searching
}

// CandidateLimit is how many vector hits a search for topK chunks needs.
func (r *Retriever) CandidateLimit(topK int) int {
	if r.question == "" {
		return r.ChunkLimit(topK)
	}
	return max(r.ChunkLimit(topK), joinedCandidates)
}

// JoinWords joins vector hits of a scope with the hits of a search for the words of the
// question in it. Without such a search, or if it gives none, the hits stay as they are.
func (r *Retriever) JoinWords(ctx context.Context, vectors []domain.ScoredChunk, embedding []float32, scope domain.VectorFilter) []domain.ScoredChunk {
	return joinHits(vectors, <-r.searchWords(ctx, embedding, scope, ""))
}

// NeedsFill reports whether a routed document gave too few chunks to answer alone, so that
// the scope fills them up.
func (r *Retriever) NeedsFill(found, topK int) bool {
	return found < routedShare(r.ChunkLimit(topK))
}

// wordHits are the hits of a search for words. found is false if the vectors answer alone.
type wordHits struct {
	chunks []domain.ScoredChunk
	found  bool
}

// searchWords starts the search for words, if the retriever has a question, and returns the
// channel of its hits. A list of allowed documents by grants has none.
func (r *Retriever) searchWords(ctx context.Context, embedding []float32, scope domain.VectorFilter, document string) <-chan wordHits {
	hits := make(chan wordHits, 1)
	if r.question == "" || scope.Authorized != nil {
		hits <- wordHits{}
		return hits
	}
	go func() {
		found := wordHits{}
		// Nobody waits for this goroutine with a recovery, so a panic would end the server.
		defer func() {
			if reason := recover(); reason != nil {
				slog.ErrorContext(ctx, "search for words panicked", "reason", reason)
				metrics.FromContext(ctx).WordSearch.WithLabelValues(string(domain.WordSearchError)).Inc()
				found = wordHits{}
			}
			hits <- found
		}()
		// The store counts and logs a search that fails. It costs hits, not the answer.
		chunks, status, _ := r.words.QueryWords(ctx, domain.WordQuery{Question: r.question, Embedding: embedding, Limit: joinedCandidates, Filter: scope, Document: document})
		found = wordHits{chunks: chunks, found: status == domain.WordSearchOK || status == domain.WordSearchNoMatch}
	}()
	return hits
}

// search returns the best hits under the filter, by vectors and, for a question, by words.
// The scope of the request decides which words are rare, also if the route picked one
// document of it.
func (r *Retriever) search(ctx context.Context, embedding []float32, topK int, filter, scope domain.VectorFilter, document string, preservePartitions bool) ([]domain.ScoredChunk, bool, error) {
	if r.question == "" {
		return r.queryFiltered(ctx, embedding, topK, filter, preservePartitions)
	}
	wordCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	words := r.searchWords(wordCtx, embedding, scope, document)
	chunks, exact, err := r.queryFiltered(ctx, embedding, r.CandidateLimit(topK), filter, preservePartitions)
	if err != nil {
		return nil, false, err
	}
	chunks = joinHits(chunks, <-words)
	return chunks[:min(len(chunks), r.ChunkLimit(topK))], exact, nil
}

// joinHits orders the hits of both searches by reciprocal rank fusion: each list gives a
// chunk 1/(joinConstant+place). Equal sums follow the vectors.
func joinHits(vectors []domain.ScoredChunk, words wordHits) []domain.ScoredChunk {
	if !words.found {
		return vectors
	}
	joined := make([]domain.ScoredChunk, 0, len(vectors)+len(words.chunks))
	at := make(map[chunkMergeKey]int, len(vectors)+len(words.chunks))
	add := func(hits []domain.ScoredChunk, search string) {
		for place, hit := range hits {
			key := chunkMergeKey{id: hit.Chunk.ID, revisionID: hit.Chunk.RevisionID}
			i, known := at[key]
			if !known {
				i, at[key] = len(joined), len(joined)
				hit.Joined, hit.MatchedBy = 0, nil
				joined = append(joined, hit)
			}
			joined[i].Joined += 1 / float64(joinConstant+place+1)
			joined[i].MatchedBy = append(joined[i].MatchedBy, search)
		}
	}
	add(vectors, domain.MatchedByVector)
	add(words.chunks, domain.MatchedByWords)
	slices.SortStableFunc(joined, func(a, b domain.ScoredChunk) int { return cmp.Compare(b.Joined, a.Joined) })
	return joined
}

// compareHits puts the better hit first: the one with the better joined place, and without
// joined places the one with the higher similarity.
func compareHits(a, b domain.ScoredChunk) int {
	return cmp.Or(cmp.Compare(b.Joined, a.Joined), cmp.Compare(b.Score, a.Score))
}
