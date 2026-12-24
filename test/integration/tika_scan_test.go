package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/stretchr/testify/require"
)

// tikaScans is an installation without a bucket and a text recognition server that answers like Tika 4.
type tikaScans struct {
	ocrServer
	url      string
	fails    atomic.Bool
	requests atomic.Int64
	received atomic.Pointer[[]byte]
	options  []handler.IngestOption
}

func newTikaScans(t *testing.T) *tikaScans {
	t.Helper()
	s := &tikaScans{ocrServer: newOCRServer(t)}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			return
		}
		s.requests.Add(1)
		file, _ := io.ReadAll(r.Body)
		s.received.Store(&file)
		if s.fails.Load() {
			rw.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"tk:content": `<html xmlns="http://www.w3.org/1999/xhtml"><body><div class="page"><div class="ocr">Detected heading of the register

Detected instruction for the delivery</div></div></body></html>`})
	}))
	t.Cleanup(server.Close)
	s.url = server.URL
	require.NoError(t, s.store.UseStoredScans(t.Context()))
	s.options = []handler.IngestOption{
		handler.WithOCR(true), handler.WithStoredScans(s.store, domain.ScanLimits{Files: 5, Bytes: 1 << 20}, 100),
		handler.WithExtractor(func(ctx context.Context, ft extractor.FileType, data []byte) (string, error) {
			return extractor.New(ft).Extract(ctx, bytes.NewReader(data))
		}),
	}
	return s
}

func (s *tikaScans) send(t *testing.T, data, id string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.IngestHandler(nil, s.store, nil, 1<<20, s.options...)(rec, privatePDF(t, data, map[string]string{"document_id": id}))
	return rec
}

func (s *tikaScans) read(t *testing.T, check func()) {
	t.Helper()
	s.run(t, ocr.NewTika(s.url, 5*time.Second, 1, s.store), func(*worker.Worker) { check() })
}

// kept returns the number of files that wait, and whether the rows of any table show the bytes of the scan.
func (s *tikaScans) kept(t *testing.T, scan string) (files int, visible bool) {
	t.Helper()
	require.NoError(t, s.store.Pool.QueryRow(t.Context(), `SELECT count(*),COALESCE(bool_or(position($1::bytea IN content)>0),FALSE) FROM waiting_scans`, []byte(scan)).Scan(&files, &visible))
	return files, visible
}

func TestScanWithoutABucketBecomesADocument(t *testing.T) {
	s := newTikaScans(t)
	scan := scannedPDF(612)
	id := privateResponse(t, s.send(t, scan, ""), http.StatusAccepted).DocumentID
	files, visible := s.kept(t, scan)
	require.Equal(t, 1, files)
	require.True(t, visible)
	require.Equal(t, id, privateResponse(t, s.send(t, scan, ""), http.StatusAccepted).DocumentID, "the same file is the same document")

	s.read(t, func() { durableStatus(t, s.store, id, "completed") })
	require.EqualValues(t, 1, s.requests.Load())
	require.Equal(t, scan, string(*s.received.Load()))
	files, _ = s.kept(t, scan)
	require.Zero(t, files)
	var source, text string
	require.NoError(t, s.store.Pool.QueryRow(t.Context(), `SELECT text_source,content FROM documents WHERE id=$1`, id).Scan(&source, &text))
	require.Equal(t, "ocr", source)
	require.True(t, strings.HasPrefix(text, "Detected heading"))
	privateResponse(t, s.send(t, scan, ""), http.StatusOK)
	files, _ = s.kept(t, scan)
	require.Zero(t, files, "a completed document needs no file")
}

func TestScanThatFailedOrWasDeletedLeavesNoFile(t *testing.T) {
	s := newTikaScans(t)
	s.fails.Store(true)
	scan := scannedPDF(612)
	id := privateResponse(t, s.send(t, scan, ""), http.StatusAccepted).DocumentID
	s.read(t, func() { durableStatus(t, s.store, id, "failed") })
	files, _ := s.kept(t, scan)
	require.Zero(t, files)

	s.fails.Store(false)
	require.Equal(t, id, privateResponse(t, s.send(t, scan, ""), http.StatusAccepted).DocumentID)
	s.read(t, func() { durableStatus(t, s.store, id, "completed") })

	other := scannedPDF(600)
	waiting := privateResponse(t, s.send(t, other, ""), http.StatusAccepted).DocumentID
	files, _ = s.kept(t, other)
	require.Equal(t, 1, files)
	require.NoError(t, s.store.DeleteDocument(t.Context(), domain.DocumentID(waiting)))
	files, _ = s.kept(t, other)
	require.Zero(t, files)
}

func TestNoScanLeavesAServerWithoutTika(t *testing.T) {
	s := newTikaScans(t)
	rec := httptest.NewRecorder()
	handler.IngestHandler(nil, s.store, nil, 1<<20, s.options[2])(rec, privatePDF(t, scannedPDF(612), nil))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"no_text"`)
	s.run(t, nil, func(*worker.Worker) { time.Sleep(100 * time.Millisecond) })
	files, _ := s.kept(t, "")
	require.Zero(t, files)
	require.Zero(t, s.requests.Load())
}
