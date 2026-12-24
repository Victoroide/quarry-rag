package integration

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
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
// also behind a hidden first slide.
func TestPresentationKeepsThePlaceOfEachSlide(t *testing.T) {
	store := durableDatabase(t)
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("EXTRACT_ISOLATION", "false")
	cfg, err := config.Load()
	require.NoError(t, err)
	router := api.NewRouter(&api.RouterDeps{Config: cfg, ChunkStore: store})

	parts := testutil.PPTXDeck(testutil.PPTXBox("Hidden cover"), testutil.PPTXTitle("Opening hours of the archive"), "", testutil.PPTXBox("Next steps of the archive"))
	testutil.HidePPTXSlide(parts, 1)
	testutil.AddPPTXNotes(parts, 2, "Say that the gates open earlier in summer.")
	deck := docxtest.Package(t, parts)
	const want = "\n\n\fOpening hours of the archive\n\n[Notes]\nSay that the gates open earlier in summer.\n\n\f\n\n\fNext steps of the archive"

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

	w := durableWorker(store, memory.NewFakeVectorStore(), embedder.NewFakeEmbedder(256))
	w.Start(t.Context())
	defer w.Shutdown()
	durableStatus(t, store, accepted.DocumentID, "completed")
	doc, err = store.GetDocument(t.Context(), domain.DocumentID(accepted.DocumentID))
	require.NoError(t, err)
	require.Equal(t, want, doc.Content)
	snapshot, err := store.LoadDocumentSnapshot(t.Context(), accepted.DocumentID)
	require.NoError(t, err)
	require.NotEmpty(t, snapshot.Chunks)
	for _, chunk := range snapshot.Chunks {
		require.False(t, strings.ContainsRune(chunk.Text, '\f'), "%q", chunk.Text)
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, presentationUpload(t, "copy.pptx", deck))
	again := privateResponse(t, rec, http.StatusOK)
	require.Equal(t, accepted.DocumentID, again.DocumentID)
}
