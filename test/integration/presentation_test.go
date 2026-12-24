package integration

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/stretchr/testify/require"
)

func presentationUpload(t *testing.T, name string, data []byte) *http.Request {
	t.Helper()
	req := docxUpload(t, "archive", "", data)
	var body bytes.Buffer
	_, err := body.ReadFrom(req.Body)
	require.NoError(t, err)
	changed := bytes.Replace(body.Bytes(), []byte("stories.docx"), []byte(name), 1)
	upload := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", bytes.NewReader(changed))
	upload.Header = req.Header
	return upload
}

// The place of each slide survives the upload, the database, the queue and the worker,
// also behind hidden slides.
func TestPresentationKeepsThePlaceOfEachSlide(t *testing.T) {
	store := durableDatabase(t)
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("EXTRACT_ISOLATION", "false")
	cfg, err := config.Load()
	require.NoError(t, err)
	router := api.NewRouter(&api.RouterDeps{Config: cfg, ChunkStore: store})

	parts := testutil.PPTXDeck(testutil.PPTXBox("Hidden cover"), testutil.PPTXBox("Hidden plan"), testutil.PPTXTitle("Opening hours of the archive"), "", testutil.PPTXBox("Next steps are a new reading room and longer hours on Sundays"))
	testutil.HidePPTXSlide(parts, 1)
	testutil.HidePPTXSlide(parts, 2)
	testutil.AddPPTXNotes(parts, 3, "Say that the gates open earlier in summer.")
	deck := docxtest.Package(t, parts)
	const want = "\n\n\f\n\n\fOpening hours of the archive\n\n[Notes]\nSay that the gates open earlier in summer.\n\n\f\n\n\fNext steps are a new reading room and longer hours on Sundays"

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, presentationUpload(t, "deck.docx", deck))
	require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "type_mismatch")

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, presentationUpload(t, "deck.pptx", deck))
	accepted := privateResponse(t, rec, http.StatusAccepted)
	doc, err := store.GetDocument(t.Context(), domain.DocumentID(accepted.DocumentID))
	require.NoError(t, err)
	require.Equal(t, want, doc.Content)

	vectors := memory.NewFakeVectorStore()
	w := durableWorker(store, vectors, embedder.NewFakeEmbedder(256))
	w.Start(t.Context())
	defer w.Shutdown()
	durableStatus(t, store, accepted.DocumentID, "completed")
	doc, err = store.GetDocument(t.Context(), domain.DocumentID(accepted.DocumentID))
	require.NoError(t, err)
	require.Equal(t, want, doc.Content)

	// The slides that a hit names, and those that a rebuild of the vectors starts from.
	slides := map[string][]int{}
	query, err := embedder.NewFakeEmbedder(256).Embed(t.Context(), "opening hours")
	require.NoError(t, err)
	hits, err := vectors.QueryAllNamespaces(t.Context(), query, 10, "")
	require.NoError(t, err)
	for _, hit := range hits {
		slides[hit.Chunk.Text], err = domain.ExtractLayoutPages(hit.Chunk.Metadata)
		require.NoError(t, err)
	}
	require.Equal(t, map[string][]int{
		"Opening hours of the archive\n\n[Notes] Say that the gates open earlier in summer.": {3},
		"Next steps are a new reading room and longer hours on Sundays":                      {5},
	}, slides)
	snapshot, err := store.LoadDocumentSnapshot(t.Context(), accepted.DocumentID)
	require.NoError(t, err)
	require.Len(t, snapshot.Chunks, len(slides))
	for _, chunk := range snapshot.Chunks {
		require.Equal(t, slides[chunk.Text], chunk.Metadata[domain.LayoutPagesKey])
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, presentationUpload(t, "copy.pptx", deck))
	again := privateResponse(t, rec, http.StatusOK)
	require.Equal(t, accepted.DocumentID, again.DocumentID)
}
