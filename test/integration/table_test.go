package integration

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

// Every row of a table survives the upload, the database, the queue and the worker, together
// with the names of its columns.
func TestTableKeepsItsRowsWhole(t *testing.T) {
	store := durableDatabase(t)
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	cfg, err := config.Load()
	require.NoError(t, err)
	router := api.NewRouter(&api.RouterDeps{Config: cfg, ChunkStore: store})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, presentationUpload(t, "prices.csv", []byte("Article;Net price\nA17;16,50\nA18;\"1\n")))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "invalid_table")

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, presentationUpload(t, "prices.csv", []byte("Article;;Net price\r\nA17;\"brass,\r\npolished\";16,50\r\nA18;;1.234,00\r\n")))
	accepted := privateResponse(t, rec, http.StatusAccepted)
	doc, err := store.GetDocument(t.Context(), domain.DocumentID(accepted.DocumentID))
	require.NoError(t, err)
	summary, err := store.GetDocumentSummary(t.Context(), domain.DocumentID(accepted.DocumentID))
	require.NoError(t, err)
	require.Equal(t, "csv", *summary.FileType)
	require.Equal(t, "Article\tcolumn 2\tNet price\nA17\t\"brass,\npolished\"\t16,50\nA18\t\t1.234,00", doc.Content)

	w := durableWorker(store, memory.NewFakeVectorStore(), embedder.NewFakeEmbedder(256))
	w.Start(t.Context())
	defer w.Shutdown()
	durableStatus(t, store, accepted.DocumentID, "completed")
	snapshot, err := store.LoadDocumentSnapshot(t.Context(), accepted.DocumentID)
	require.NoError(t, err)
	require.Len(t, snapshot.Chunks, 1)
	lines := strings.Split(snapshot.Chunks[0].Text, "\n")
	for _, row := range [][]string{{"A17", "brass, polished", "16,50"}, {"A18", "1.234,00"}} {
		line := lines[len(lines)-2]
		if row[0] == "A18" {
			line = lines[len(lines)-1]
		}
		for _, cell := range row {
			require.Contains(t, line, cell)
		}
	}
	require.Contains(t, snapshot.Chunks[0].Text, "Net price")
}
