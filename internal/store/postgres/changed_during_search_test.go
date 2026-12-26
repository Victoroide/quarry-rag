package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// changingSearch runs change after the given search has read its hits and before PostgreSQL checks them.
type changingSearch struct {
	*VectorStore
	searches, at int
	change       func()
}

func (s *changingSearch) QueryFilteredWithExactness(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	hits, exact, err := s.VectorStore.QueryFilteredWithExactness(ctx, embedding, topK, filter)
	s.searches++
	if s.searches == s.at {
		s.change()
	}
	return hits, exact, err
}

type fixedQuery struct{}

func (fixedQuery) Embed(context.Context, string) ([]float32, error) { return []float32{1, 1, 1}, nil }

// TestSearchReportsADocumentThatWasCutMeanwhile exchanges the chunks of a document between a search and the check
// of its hits. All hits are then of the earlier cut. A query that only drops them would answer as if the document did
// not exist, although it was in the store all the time. With another document in the scope, the route can choose that
// one when the probe loses the better document.
func TestSearchReportsADocumentThatWasCutMeanwhile(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	for _, route := range []struct {
		policy, mode string
		searches     int
	}{
		{config.RoutingPolicyLegacy, "global", 1},
		{config.RoutingPolicyLegacy, "local", 2},
		{config.RoutingPolicyLegacy, "auto", 2},
		{config.RoutingPolicyEvidence, "global", 1},
		{config.RoutingPolicyEvidence, "local", 2},
		{config.RoutingPolicyEvidence, "auto", 1},
	} {
		for at := range route.searches {
			for _, other := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %s, search %d, another document %t", route.policy, route.mode, at+1, other), func(t *testing.T) {
					id := storeCut(ctx, t, c, recutText+uuid.NewString(), 40)
					scope := []string{string(id)}
					if other {
						// It ranks behind the first one and has enough chunks to answer alone.
						scope = append(scope, string(storeNear(ctx, t, c, recutText+recutText+uuid.NewString(), 12, []float32{1, 0, 0})))
					}
					doc := loadStored(ctx, t, c, id)
					store := &changingSearch{VectorStore: v, at: at + 1, change: func() {
						exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
						require.NoError(t, err)
						require.True(t, exchanged)
					}}
					ret := retriever.NewRetriever(store, fixedQuery{}, 0.5, 10)
					visibility := Visibility{Pool: c.Pool}
					qc := &pipeline.QueryContext{OriginalQuery: "What does the third sentence say?", RequestedMode: route.mode, MaxChunks: 10,
						AllowedDocumentIDs: scope, EvidenceVisibility: visibility}
					_, err := pipeline.RunRetrievalPipeline(ctx, qc, []pipeline.QueryStage{
						pipeline.NewRoutingStageWithConfig(ret, visibility, Previews{Pool: c.Pool}, pipeline.RoutingConfigFromConfig(&config.Config{RoutingPolicy: route.policy})),
						pipeline.NewRetrievalStageWithVisibility(ret, visibility),
					})
					require.Greater(t, store.searches, at, "the exchange happened")
					if err == nil {
						err = qc.CheckEvidenceScope(ctx)
					}
					if err != nil {
						require.ErrorIs(t, err, pipeline.ErrEvidenceScopeChanged)
						return
					}
					require.True(t, slices.ContainsFunc(qc.RetrievedChunks, func(hit domain.ScoredChunk) bool { return hit.Chunk.DocumentID == id }),
						"the query answers as if the document did not exist")
				})
			}
		}
	}
}

// storeNear stores a text as a worker does. Every chunk gets the given vector.
func storeNear(ctx context.Context, t *testing.T, c *Client, text string, size int, vector []float32) domain.DocumentID {
	t.Helper()
	req := jobsRequest(text)
	req.CallerSupplied, req.DocType = true, "manual"
	_, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	job, err := c.ClaimJob(ctx, "recut-test", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	done, err := c.CompleteJob(ctx, *job, nearChunks(ctx, job.Document.ID, text, size, vector), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	return job.Document.ID
}

func nearChunks(ctx context.Context, id domain.DocumentID, text string, size int, vector []float32) []domain.Chunk {
	chunks := recutChunks(ctx, id, text, size)
	for i := range chunks {
		chunks[i].Embedding = vector
	}
	return chunks
}

// bothSearches runs change when the search for vectors and the one for words have read their hits. A search for
// words that fails costs only hits and a line in the log, so the test looks at its status itself.
type bothSearches struct {
	*VectorStore
	t      *testing.T
	read   atomic.Int32
	change func()
}

func (s *bothSearches) done() {
	if s.read.Add(1) == 2 && s.change != nil {
		s.change()
	}
}

func (s *bothSearches) QueryFilteredWithExactness(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	hits, exact, err := s.VectorStore.QueryFilteredWithExactness(ctx, embedding, topK, filter)
	s.done()
	return hits, exact, err
}

func (s *bothSearches) QueryWords(ctx context.Context, query domain.WordQuery) ([]domain.ScoredChunk, domain.WordSearchStatus, error) {
	hits, status, err := s.VectorStore.QueryWords(ctx, query)
	assert.NoError(s.t, err)
	assert.Contains(s.t, []domain.WordSearchStatus{domain.WordSearchOK, domain.WordSearchNoMatch}, status)
	s.done()
	return hits, status, err
}

// queryBoth asks for KX-200 through both searches of a store and returns the hits of the document id. change runs
// between the searches and the check of their hits.
func queryBoth(ctx context.Context, t *testing.T, v *VectorStore, policy, mode string, scope []string, id domain.DocumentID, change func()) (hits []domain.ScoredChunk, err error) {
	t.Helper()
	store := &bothSearches{VectorStore: v, t: t, change: change}
	ret := retriever.NewRetriever(store, fixedQuery{}, 0.5, 10, retriever.WithWordSearch(store))
	visibility := Visibility{Pool: v.client.Pool}
	qc := &pipeline.QueryContext{OriginalQuery: "KX-200", RequestedMode: mode, MaxChunks: 10, AllowedDocumentIDs: scope, EvidenceVisibility: visibility}
	_, err = pipeline.RunRetrievalPipeline(ctx, qc, []pipeline.QueryStage{
		pipeline.NewRoutingStageWithConfig(ret, visibility, Previews{Pool: v.client.Pool}, pipeline.RoutingConfigFromConfig(&config.Config{RoutingPolicy: policy})),
		pipeline.NewRetrievalStageWithVisibility(ret, visibility),
	})
	require.EqualValues(t, 2, store.read.Load(), "one search for vectors and one for words")
	for _, hit := range qc.RetrievedChunks {
		if hit.Chunk.DocumentID == id {
			hits = append(hits, hit)
		}
	}
	return hits, err
}

// foundBy names the searches that found the hits.
func foundBy(hits []domain.ScoredChunk) (searches []string) {
	for _, hit := range hits {
		searches = append(searches, hit.MatchedBy...)
	}
	slices.Sort(searches)
	return slices.Compact(searches)
}

var (
	nearQuestion, farFromQuestion = []float32{1, 1, 1}, []float32{-1, -1, -1}
	// searchedDocuments are found by one search or by both.
	searchedDocuments = []struct {
		name, text string
		vector     []float32
		found      []string
	}{
		{"by words", "The valve KX-200 is at the inlet. ", farFromQuestion, []string{domain.MatchedByWords}},
		{"by vectors", "", nearQuestion, []string{domain.MatchedByVector}},
		{"by both", "The valve KX-200 is at the inlet. ", nearQuestion, []string{domain.MatchedByVector, domain.MatchedByWords}},
	}
)

// storeOther stores a document with more chunks near the question than the search for vectors returns, so that it hides
// one with a far vector.
func storeOther(ctx context.Context, t *testing.T, c *Client) string {
	t.Helper()
	return string(storeNear(ctx, t, c, strings.Repeat("The pump stands in the cellar and the list of its parts hangs on the wall. ", 60), 12, []float32{1, 1, .5}))
}

// exchangeCut gives a document other chunks with the given vector.
func exchangeCut(ctx context.Context, t *testing.T, c *Client, doc *StoredDocument, vector []float32) {
	exchanged, err := c.ExchangeChunks(ctx, doc, "", nearChunks(ctx, doc.ID, doc.Text, 12, vector))
	assert.NoError(t, err)
	assert.True(t, exchanged)
}

// TestSearchForWordsReportsADocumentThatWasCutMeanwhile exchanges or deletes a document after both searches.
func TestSearchForWordsReportsADocumentThatWasCutMeanwhile(t *testing.T) {
	c, v, words := wordsDatabase(t)
	v.RouteCompletion()
	ctx := t.Context()
	other := storeOther(ctx, t, c)
	for _, tt := range searchedDocuments {
		for _, route := range []struct{ policy, mode string }{{config.RoutingPolicyLegacy, "global"}, {config.RoutingPolicyEvidence, "auto"}} {
			t.Run(tt.name+", "+route.policy+" "+route.mode, func(t *testing.T) {
				id := storeNear(ctx, t, c, tt.text+recutText, 40, tt.vector)
				require.NoError(t, words.Refresh(ctx))
				query := func(change func()) ([]domain.ScoredChunk, error) {
					return queryBoth(ctx, t, v, route.policy, route.mode, []string{string(id), other}, id, change)
				}
				hits, err := query(nil)
				require.NoError(t, err)
				require.Equal(t, tt.found, foundBy(hits))

				doc := loadStored(ctx, t, c, id)
				_, err = query(func() { exchangeCut(ctx, t, c, doc, tt.vector) })
				require.ErrorIs(t, err, pipeline.ErrEvidenceScopeChanged)
				hits, err = query(nil)
				require.NoError(t, err)
				require.Equal(t, tt.found, foundBy(hits))

				hits, err = query(func() { assert.NoError(t, c.DeleteDocument(ctx, id)) })
				require.NoError(t, err, "a deleted document is no change to report")
				require.Empty(t, hits)
			})
		}
	}
}

// TestLoginsKeepTheirSearches queries with the rights that the guide gives to the server, and with rights on the
// columns that a query needed before. Such a login answers as before, until it may read which transaction wrote a row.
func TestLoginsKeepTheirSearches(t *testing.T) {
	c, v, words := wordsDatabase(t)
	v.RouteCompletion()
	ctx := t.Context()
	other := storeOther(ctx, t, c)
	dsn := c.Pool.Config().ConnString()
	const service, columns, searches = "quarry_service", "quarry_columns", "quarry_searches"
	all := append(slices.Clone(servingRoles), columns, searches)
	roles := newGrantRoles(t, dsn, all...)
	name := func(login string) string { return pgx.Identifier{roles.name(login)}.Sanitize() }
	for _, login := range all {
		grantExec(t, c, "CREATE ROLE "+name(login))
	}
	grantExec(t, c, publishedServingSQL(t, roles, "grant-catalog.md", "GRANT USAGE ON SCHEMA public"))
	grantExec(t, c, publishedServingSQL(t, roles, "grant-catalog.md", "ON public.chunk_vectors TO quarry_service"))
	const searchColumns = "id,status,incarnation,doc_type,collection,scoped_vectors,vector_attempt,vector_mutation_pending,vector_incarnation_required"
	for login, documents := range map[string]string{searches: searchColumns, columns: searchColumns + ",content_preview,untagged_since,chunk_count"} {
		grantExec(t, c, `GRANT USAGE ON SCHEMA public TO `+name(login))
		grantExec(t, c, `GRANT SELECT (`+documents+`) ON documents TO `+name(login))
		grantExec(t, c, strings.ReplaceAll(publishedSQL(t, "grant-catalog.md", "SELECT (chunk_id"), service, name(login)))
	}
	grantExec(t, c, `GRANT SELECT (id,document_id,chunk_index,text) ON chunks TO `+name(columns))
	grantExec(t, c, `GRANT EXECUTE ON FUNCTION hosted_vector_revision_visible(uuid,uuid) TO `+name(columns))
	stores := map[string]*VectorStore{}
	for _, login := range []string{service, columns, searches} {
		grantExec(t, c, `GRANT SELECT ON chunk_words TO `+name(login))
		store, err := OpenGenerationVectorStore(ctx, grantRoleClient(t, dsn, "SET SESSION AUTHORIZATION "+name(login)), 3, LegacyGeneration, WithChunkWords())
		require.NoError(t, err)
		stores[login] = store
	}

	for _, tt := range searchedDocuments {
		t.Run(tt.name, func(t *testing.T) {
			id := storeNear(ctx, t, c, tt.text+recutText, 40, tt.vector)
			require.NoError(t, words.Refresh(ctx))
			cutDuringQuery := func(login string) ([]domain.ScoredChunk, error) {
				t.Helper()
				require.NoError(t, stores[login].Words().Refresh(ctx))
				hits, err := queryBoth(ctx, t, stores[login], config.RoutingPolicyLegacy, "global", []string{string(id), other}, id, nil)
				require.NoError(t, err)
				require.Equal(t, tt.found, foundBy(hits), login)
				doc := loadStored(ctx, t, c, id)
				hits, err = queryBoth(ctx, t, stores[login], config.RoutingPolicyLegacy, "global", []string{string(id), other}, id, func() { exchangeCut(ctx, t, c, doc, tt.vector) })
				exchanged, exchangeErr := c.ExchangeChunks(ctx, loadStored(ctx, t, c, id), "", nearChunks(ctx, id, doc.Text, 40, tt.vector))
				require.NoError(t, exchangeErr)
				require.True(t, exchanged)
				return hits, err
			}
			_, err := cutDuringQuery(service)
			require.ErrorIs(t, err, pipeline.ErrEvidenceScopeChanged)

			hits, err := cutDuringQuery(columns)
			require.NoError(t, err, "the query answers as before")
			require.Empty(t, hits)
			_, err = c.Pool.Exec(ctx, `GRANT SELECT (xmin) ON documents, chunks TO `+name(columns))
			require.NoError(t, err)
			_, err = cutDuringQuery(columns)
			require.ErrorIs(t, err, pipeline.ErrEvidenceScopeChanged)
			_, err = c.Pool.Exec(ctx, `REVOKE SELECT (xmin) ON documents, chunks FROM `+name(columns))
			require.NoError(t, err)

			require.NoError(t, stores[searches].Words().Refresh(ctx))
			found, err := stores[searches].QueryFiltered(ctx, tt.vector, 100, domain.VectorFilter{})
			require.NoError(t, err)
			require.NotEmpty(t, found)
			byWords, status, err := stores[searches].QueryWords(ctx, domain.WordQuery{Question: "KX-200", Embedding: nearQuestion, Limit: 10})
			require.NoError(t, err)
			if slices.Contains(tt.found, domain.MatchedByWords) {
				require.Equal(t, domain.WordSearchOK, status)
				require.Contains(t, byWords[0].Chunk.Text, "KX-200")
			}
		})
	}
}
