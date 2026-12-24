package integration

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/stretchr/testify/require"
)

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) count(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), text)
}

// scanReader reads whole documents, single pages and layouts, or fails.
type scanReader struct{ err error }

const detectedText = "Text that detection read from the scan"

func (r scanReader) Extract(context.Context, domain.Job) (string, error) { return detectedText, r.err }

func (r scanReader) ExtractPages(ctx context.Context, _, _, _ string, pages int, accepted func(context.Context) error) (ocr.PageResults, error) {
	if err := accepted(ctx); err != nil {
		return ocr.PageResults{}, err
	}
	result := ocr.PageResults{Pages: map[int]ocr.Page{}}
	for number := 1; number <= pages; number++ {
		result.Pages[number] = ocr.Page{Present: true, Text: detectedText}
	}
	return result, r.err
}

func (r scanReader) AnalyzePages(ctx context.Context, _, _, _ string, pages int, accepted func(context.Context) error) (ocr.LayoutResults, error) {
	if err := accepted(ctx); err != nil {
		return ocr.LayoutResults{}, err
	}
	result := ocr.LayoutResults{Pages: map[int]ocr.LayoutPage{}}
	for number := 1; number <= pages; number++ {
		result.Pages[number] = ocr.LayoutPage{Present: true, Text: detectedText, Sections: []domain.LayoutSection{{Page: number, Text: detectedText}}}
	}
	return result, r.err
}

// ocrServer is one installation whose OCR is switched on and off between runs.
type ocrServer struct {
	store   *pgstore.Client
	objects *privateUploadObjects
	vectors *memory.FakeVectorStore
}

func newOCRServer(t *testing.T) ocrServer {
	t.Helper()
	return ocrServer{store: durableDatabase(t), objects: &privateUploadObjects{saved: map[string]string{}}, vectors: memory.NewFakeVectorStore()}
}

func (s ocrServer) run(t *testing.T, detector worker.TextExtractor, check func(*worker.Worker)) {
	t.Helper()
	w := worker.New(s.store, []pipeline.Stage{
		pipeline.NewChunkStage(chunker.NewChunker(32, 4)), pipeline.NewEmbedStage(embedder.NewFakeEmbedder(256), 2), pipeline.NewPersistStage(s.vectors),
	}, s.vectors, worker.Options{Workers: 2, PollInterval: 10 * time.Millisecond, OCR: detector})
	w.Start(t.Context())
	defer w.Shutdown()
	check(w)
}

func (s ocrServer) upload(t *testing.T, data, id string, opts ...handler.IngestOption) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.IngestHandler(nil, s.store, s.objects, 1<<20, opts...)(rec, privatePDF(t, data, map[string]string{"document_id": id}))
	return rec
}

// The upload options of a server for each PDF mode.
var (
	imageOnlyOCR = []handler.IngestOption{handler.WithOCR(true)}
	mixedOCR     = []handler.IngestOption{handler.WithOCR(true), handler.WithMixedPDFOCR(func(ctx context.Context, data []byte) (domain.PDFPages, error) {
		return extractor.ExtractPDFPages(ctx, bytes.NewReader(data))
	})}
	layoutOCR = append(slices.Clone(mixedOCR), handler.WithPDFLayout(true))
)

func scannedPDF(width int) string {
	return string(testutil.PDFWithPageStreams(fmt.Sprintf("q %d 0 0 792 0 0 cm /Scan Do Q", width)))
}

// An operator switches OCR off while scanned PDFs wait in the queue.
func TestIngestionContinuesWithoutOCR(t *testing.T) {
	for _, tc := range []struct {
		name  string
		modes [][]handler.IngestOption
	}{
		{"image-only scan waits", [][]handler.IngestOption{imageOnlyOCR}},
		{"mixed PDF waits", [][]handler.IngestOption{mixedOCR}},
		{"layout PDF waits", [][]handler.IngestOption{layoutOCR}},
		{"all wait", [][]handler.IngestOption{imageOnlyOCR, mixedOCR, layoutOCR}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &lockedLog{}
			testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(logs, nil)))
			server := newOCRServer(t)
			warning := fmt.Sprintf(`level=WARN msg="ingestion jobs wait for a worker with OCR" jobs=%d`, len(tc.modes))
			var waiting []string
			for i, mode := range tc.modes {
				waiting = append(waiting, privateResponse(t, server.upload(t, scannedPDF(600+i), "", mode...), http.StatusAccepted).DocumentID)
			}

			server.run(t, nil, func(w *worker.Worker) {
				for _, body := range []string{`{"content":"The first note after the switch."}`, `{"content":"The second note after the switch."}`} {
					durableStatus(t, server.store, privateResponse(t, durableSubmit(t, w, server.store, body), http.StatusAccepted).DocumentID, "completed")
				}
			})
			for _, id := range waiting {
				var status string
				var attempts int
				require.NoError(t, server.store.Pool.QueryRow(t.Context(), `SELECT d.status,j.attempts FROM documents d JOIN ingest_jobs j ON j.document_id=d.id WHERE d.id=$1`, id).Scan(&status, &attempts))
				require.Equal(t, "processing", status)
				require.Zero(t, attempts)
				require.Zero(t, logs.count(id), "no line names the PDF")
			}
			require.Equal(t, 1, logs.count(warning))
			require.Zero(t, logs.count("sample.pdf"))

			// A server with OCR completes the PDFs, and nothing waits any more.
			server.run(t, scanReader{}, func(*worker.Worker) {
				for _, id := range waiting {
					durableStatus(t, server.store, id, "completed")
				}
			})
			server.run(t, nil, func(*worker.Worker) { time.Sleep(50 * time.Millisecond) })
			require.Equal(t, 1, logs.count("ingestion jobs wait for a worker with OCR"))
		})
	}
}

// A repeated upload of a PDF whose detection failed changes nothing until a server has OCR again.
func TestFailedPDFKeepsItsErrorWithoutOCR(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   []handler.IngestOption
		status int
		body   string
	}{
		{"image-only scan", imageOnlyOCR, http.StatusUnprocessableEntity, `{"error":"extraction","message":"document contains no readable text","code":"no_text"}`},
		{"mixed PDF", mixedOCR, http.StatusServiceUnavailable, `{"error":"extraction","message":"document extraction is unavailable","code":"unavailable"}`},
		{"layout PDF", layoutOCR, http.StatusConflict, `{"error":"conflict","message":"document_id already exists with different content"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newOCRServer(t)
			scan := scannedPDF(600)
			id := privateResponse(t, server.upload(t, scan, "", tc.mode...), http.StatusAccepted).DocumentID
			server.run(t, scanReader{err: domain.Permanent(ocr.ErrDetectionFailed)}, func(*worker.Worker) { durableStatus(t, server.store, id, "failed") })
			state := func() (document string, jobs int) {
				t.Helper()
				require.NoError(t, server.store.Pool.QueryRow(t.Context(), `SELECT jsonb_build_array(to_jsonb(d),to_jsonb(p))::text,(SELECT count(*) FROM ingest_jobs)
					FROM documents d LEFT JOIN document_pdf_extractions p ON p.document_id=d.id WHERE d.id=$1`, id).Scan(&document, &jobs))
				return document, jobs
			}
			before, _ := state()

			refused := server.upload(t, scan, id)
			require.Equal(t, tc.status, refused.Code, refused.Body.String())
			require.JSONEq(t, tc.body, refused.Body.String())
			after, jobs := state()
			require.Equal(t, before, after)
			require.Zero(t, jobs)

			privateResponse(t, server.upload(t, scan, id, tc.mode...), http.StatusAccepted)
			server.run(t, scanReader{}, func(*worker.Worker) { durableStatus(t, server.store, id, "completed") })
		})
	}
}
