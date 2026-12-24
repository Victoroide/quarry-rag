package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestANamedIndexGetsItsTableAtTheStart has an index of a reindex that ran before the setting.
func TestANamedIndexGetsItsTableAtTheStart(t *testing.T) {
	pg, err := pgstore.NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.Background())) })
	require.NoError(t, pg.RunMigrations(t.Context()))
	_, err = pgstore.CreateGenerationVectorStore(t.Context(), pg, 16, "g2")
	require.NoError(t, err)
	cfg := &config.Config{VectorStore: "postgres", EmbeddingDimensions: 16, VectorGeneration: "g2"}
	for _, on := range []bool{false, true, true} {
		cfg.KeywordSearch = on
		store, openErr := newPostgresVectors(t.Context(), cfg, pg)
		require.NoError(t, openErr)
		require.Equal(t, on, store.Words() != nil)
		words, wordsErr := pg.ChunkWords("g2")
		require.NoError(t, wordsErr)
		state, stateErr := words.State(t.Context())
		require.NoError(t, stateErr)
		require.Equal(t, on, state.Exists)
	}
}

// TestKeywordSearchFindsACodeInOneChunk goes from the setting to the hits of a question. The
// embedder gives vectors without a meaning, so only the words can find the code.
func TestKeywordSearchFindsACodeInOneChunk(t *testing.T) {
	pg, err := pgstore.NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.Background())) })
	require.NoError(t, pg.RunMigrations(t.Context()))
	hasTable := func() (exists bool) {
		require.NoError(t, pg.Pool.QueryRow(t.Context(), `SELECT to_regclass('chunk_words') IS NOT NULL`).Scan(&exists))
		return exists
	}
	cfg := &config.Config{VectorStore: "postgres", EmbeddingDimensions: 16, LocalRetrievalThreshold: 0.7, MaxChunksPerQuery: 5}

	store, err := newPostgresVectors(t.Context(), cfg, pg)
	require.NoError(t, err)
	require.Nil(t, store.Words())
	require.False(t, hasTable(), "without the setting nothing is added")

	cfg.KeywordSearch = true
	store, err = newPostgresVectors(t.Context(), cfg, pg)
	require.NoError(t, err)
	require.True(t, hasTable())
	stop := maintainWords(t.Context(), store.Words())
	t.Cleanup(stop)

	emb := embedder.NewFakeEmbedder(cfg.EmbeddingDimensions)
	document := uuid.NewString()
	_, err = pg.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,chunk_count) VALUES($1,'text','completed',120)`, document)
	require.NoError(t, err)
	var chunks []domain.Chunk
	for i := range 120 {
		text := fmt.Sprintf("Valve number %d closes the main line.", i)
		if i == 77 {
			text = "The seal KX-200 belongs to the main line."
		}
		vector, embedErr := emb.Embed(t.Context(), text)
		require.NoError(t, embedErr)
		chunks = append(chunks, domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(document), Index: i, Text: text, TokenCount: 10, Embedding: vector})
	}
	require.NoError(t, store.Upsert(t.Context(), "", chunks))

	components, err := assembleQueryComponents(cfg, store, emb, retriever.WithWordSearch(store))
	require.NoError(t, err)
	const question = "KX-200"
	require.Eventually(t, func() bool {
		result, searchErr := components.retriever.ForQuestion(question).Retrieve(t.Context(), question, retriever.RetrievalModeGlobal, 5, domain.VectorFilter{})
		return searchErr == nil && slices.ContainsFunc(result.Chunks, func(hit domain.ScoredChunk) bool {
			return hit.Chunk.Index == 77 && slices.Contains(hit.MatchedBy, domain.MatchedByWords)
		})
	}, 10*time.Second, 50*time.Millisecond)
	stop()
}

// TestTheServerSearchesForWords starts the whole server with an embedding service that gives
// each text the same vector. Only the server shows that it connects the search for words.
func TestTheServerSearchesForWords(t *testing.T) {
	provider, _ := countingProvider(t)
	addr, stop := startOfflineServer(t, map[string]string{
		"GO_RAG_FAKE_MODE": "false", "VECTOR_STORE": "postgres", "EMBEDDING_DIMENSIONS": "2", "OPENAI_BASE_URL": provider, "KEYWORD_SEARCH": "on",
		"EMBEDDING_PROVIDER": "openai", "OPENAI_EMBEDDING_MODEL": "embed", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat",
	})
	send := func(method, path, body string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Transport: withServiceToken{}}).Do(req)
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Less(t, resp.StatusCode, 300, "%s", data)
		return string(data)
	}
	var accepted struct {
		DocumentID string `json:"document_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(send(http.MethodPost, "/ingest", `{"content":"The seal KX-200 closes the valve."}`)), &accepted))
	require.Eventually(t, func() bool {
		return strings.Contains(send(http.MethodGet, "/documents/"+accepted.DocumentID, ""), `"status":"completed"`)
	}, 20*time.Second, 50*time.Millisecond)
	require.Contains(t, send(http.MethodPost, "/query", `{"query":"KX-200"}`), `"matched_by":["vector","words"]`)
	require.NoError(t, stop())
}
