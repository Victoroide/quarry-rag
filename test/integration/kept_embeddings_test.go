package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/stretchr/testify/require"
)

// boundedEmbedder answers as many requests as left allows. The others wait until their attempt ends.
type boundedEmbedder struct {
	domain.EmbeddingProvider
	left, answered atomic.Int64
}

func (e *boundedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if text == "ping" { // The worker asks whether the server is there.
		return e.EmbeddingProvider.Embed(ctx, text)
	}
	if e.left.Add(-1) < 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	e.answered.Add(1)
	return e.EmbeddingProvider.Embed(ctx, text)
}

func TestADocumentLongerThanOneAttemptCompletes(t *testing.T) {
	c, err := pgstore.NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	vectors, err := pgstore.NewVectorStore(t.Context(), c, 64)
	require.NoError(t, err)

	var text strings.Builder
	for i := range 200 {
		fmt.Fprintf(&text, "Section %d of the manual describes valve %d and its pressure. ", i, 1000+i)
	}
	chk, fake := chunker.NewChunker(32, 4), embedder.NewFakeEmbedder(64)
	model := &boundedEmbedder{EmbeddingProvider: fake}
	w := worker.New(c, []pipeline.Stage{pipeline.NewChunkStage(chk), pipeline.NewEmbedStage(model, 2), pipeline.NewPersistStage(vectors)}, vectors,
		worker.Options{Workers: 1, MaxAttempts: 3, Lease: time.Minute, JobTimeout: 3 * time.Second, PollInterval: 10 * time.Millisecond, OutageLimit: time.Hour, Owner: "integration"})
	body, err := json.Marshal(map[string]string{"content": text.String()})
	require.NoError(t, err)
	response := durableSubmit(t, w, c, string(body))
	require.Equal(t, 202, response.Code, response.Body.String())
	var accepted handler.IngestResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &accepted))

	chunks := chk.Chunk(domain.DocumentID(accepted.DocumentID), strings.TrimSpace(text.String()))
	texts := map[string]bool{}
	for _, chunk := range chunks {
		texts[chunk.Text] = true
	}
	require.Len(t, texts, len(chunks), "every chunk has a text of its own")
	first := int64(len(chunks) * 6 / 10)
	model.left.Store(first)
	w.Start(t.Context())
	defer w.Shutdown()
	require.Eventually(t, func() bool {
		var waits bool
		scanErr := c.Pool.QueryRow(t.Context(), `SELECT state='pending' AND attempts=1 FROM ingest_jobs WHERE document_id=$1`, accepted.DocumentID).Scan(&waits)
		return scanErr == nil && waits
	}, 20*time.Second, 10*time.Millisecond)
	require.Equal(t, first, model.answered.Load())
	var stored int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM chunk_vectors WHERE document_id=$1`, accepted.DocumentID).Scan(&stored))
	require.Zero(t, stored, "no vector is stored before the document is complete")

	model.left.Store(int64(len(chunks)))
	_, err = c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET next_attempt_at=now() WHERE document_id=$1`, accepted.DocumentID)
	require.NoError(t, err)
	durableStatus(t, c, accepted.DocumentID, "completed")
	require.EqualValues(t, len(chunks), model.answered.Load(), "the second attempt sends only the missing chunks")

	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM chunk_vectors WHERE document_id=$1`, accepted.DocumentID).Scan(&stored))
	require.Len(t, chunks, stored)
	for _, chunk := range chunks {
		vector, embedErr := fake.Embed(t.Context(), chunk.Text)
		require.NoError(t, embedErr)
		found, queryErr := vectors.QueryFiltered(t.Context(), vector, 1, domain.VectorFilter{})
		require.NoError(t, queryErr)
		require.Len(t, found, 1)
		require.Equal(t, chunk.Text, found[0].Chunk.Text)
		require.InDelta(t, 1, found[0].Score, 1e-5)
	}
}
