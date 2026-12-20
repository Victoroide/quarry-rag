package handler

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
)

const (
	committedReadTimeout  = 2 * time.Second
	committedWriteTimeout = 200 * time.Millisecond
	committedWork         = 2 * committedWriteTimeout
)

// countingAcceptor accepts every document and counts the acceptances.
type countingAcceptor struct {
	domain.ChunkStore
	mu       sync.Mutex
	accepted int
}

func (s *countingAcceptor) AcceptDocument(_ context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepted++
	return domain.AcceptResult{DocumentID: req.Document.ID, Outcome: domain.AcceptAccepted}, nil
}

func (s *countingAcceptor) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// slowExtraction is an extractor that takes committedWork.
func slowExtraction() IngestOption {
	return WithExtractor(func(ctx context.Context, _ extractor.FileType, _ []byte) (string, error) {
		select {
		case <-time.After(committedWork):
			return "extracted text of the uploaded report", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
}

// slowGuardedStore takes committedWork before the deletion guard.
type slowGuardedStore struct{ *guardedStore }

func (s slowGuardedStore) WithLegacyDeletion(ctx context.Context, id domain.DocumentID, fn func(domain.LegacyDocumentStore) error) error {
	time.Sleep(committedWork)
	return s.guardedStore.WithLegacyDeletion(ctx, id, fn)
}

func committedUpload(t *testing.T) (contentType string, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "report.pdf")
	require.NoError(t, err)
	_, err = part.Write([]byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return mw.FormDataContentType(), buf.Bytes()
}

func withVerifiedSubject(h http.Handler) http.Handler {
	principal := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subject := middleware.VerifiedSubject{Principal: principal, ExpiresAt: time.Now().Add(time.Minute)}
		h.ServeHTTP(w, r.WithContext(middleware.ContextWithSubject(r.Context(), subject)))
	})
}

// sendWithPause sends body with its second half held back for pause.
func sendWithPause(t *testing.T, srv *httptest.Server, method, path, contentType string, body []byte, pause time.Duration) (int, error) {
	t.Helper()
	var reader io.Reader = http.NoBody
	if body != nil {
		pr, pw := io.Pipe()
		go func() {
			half := len(body) / 2
			_, _ = pw.Write(body[:half])
			time.Sleep(pause)
			_, _ = pw.Write(body[half:])
			_ = pw.Close()
		}()
		reader = pr
	}
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, reader)
	require.NoError(t, err)
	if body != nil {
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, err = io.ReadAll(resp.Body)
	return resp.StatusCode, err
}

// TestCommittedWorkKeepsItsResponse serves real handlers behind a server whose
// write timeout is shorter than the request body or the work before the
// response. Without ResponseDeadline each request takes effect once and the
// client gets no response.
func TestCommittedWorkKeepsItsResponse(t *testing.T) {
	uploadType, upload := committedUpload(t)
	jsonBody := []byte(`{"content":"a document whose body arrives slowly"}`)
	type route struct {
		name        string
		build       func() (http.Handler, func() int)
		method      string
		path        string
		contentType string
		body        []byte
		pause       time.Duration
		status      int
	}
	routes := []route{
		{name: "service upload, slow body and extraction", method: http.MethodPost, path: "/ingest", contentType: uploadType, body: upload, pause: committedWork, status: http.StatusAccepted,
			build: func() (http.Handler, func() int) {
				store := &countingAcceptor{}
				return IngestHandler(nil, store, nil, 1<<20, WithContentDedup(domain.ContentDedupOff), slowExtraction()), store.count
			}},
		{name: "service upload, fast body and slow extraction", method: http.MethodPost, path: "/ingest", contentType: uploadType, body: upload, status: http.StatusAccepted,
			build: func() (http.Handler, func() int) {
				store := &countingAcceptor{}
				return IngestHandler(nil, store, nil, 1<<20, WithContentDedup(domain.ContentDedupOff), slowExtraction()), store.count
			}},
		{name: "service JSON ingest, slow body", method: http.MethodPost, path: "/ingest", contentType: "application/json", body: jsonBody, pause: committedWork, status: http.StatusAccepted,
			build: func() (http.Handler, func() int) {
				store := &countingAcceptor{}
				return IngestHandler(nil, store, nil, 1<<20, WithContentDedup(domain.ContentDedupOff)), store.count
			}},
		{name: "grants upload, slow body and extraction", method: http.MethodPost, path: "/ingest", contentType: uploadType, body: upload, pause: committedWork, status: http.StatusAccepted,
			build: func() (http.Handler, func() int) {
				store := &ownedStore{result: domain.AcceptAccepted, targets: map[string]domain.OwnedTarget{}}
				h := IngestHandler(nil, store, nil, 1<<20, WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff), slowExtraction())
				return withVerifiedSubject(h), func() int { return len(store.accepted) }
			}},
		{name: "grants JSON ingest, slow body", method: http.MethodPost, path: "/ingest", contentType: "application/json", body: jsonBody, pause: committedWork, status: http.StatusAccepted,
			build: func() (http.Handler, func() int) {
				store := &ownedStore{result: domain.AcceptAccepted, targets: map[string]domain.OwnedTarget{}}
				h := IngestHandler(nil, store, nil, 1<<20, WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff))
				return withVerifiedSubject(h), func() int { return len(store.accepted) }
			}},
		{name: "query, slow body and synthesis", method: http.MethodPost, path: "/query", contentType: "application/json", body: []byte(`{"query":"archive evidence"}`), pause: committedWork, status: http.StatusOK,
			build: func() (http.Handler, func() int) {
				cfg := &config.Config{MaxChunksPerQuery: 10, BedrockFallbackModel: "fallback", QueryTimeout: time.Minute, SynthesisTimeout: time.Minute, QueryConcurrency: 1, QueryQueueTimeout: time.Minute}
				var synthesized atomic.Int32
				converser := deadlineConverser(func(ctx context.Context) (*bedrockruntime.ConverseOutput, error) {
					select {
					case <-time.After(committedWork):
						synthesized.Add(1)
						return deadlineOutput("Archive evidence answers it.", brtypes.StopReasonEndTurn), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
				embedder := deadlineEmbedder{release: closedChannel()}
				return deadlineQueryHandler(cfg, embedder, converser), func() int { return int(synthesized.Load()) }
			}},
		{name: "ID-only deletion with reservations, slow guard", method: http.MethodDelete, path: "/documents/" + deletionTestDocument, status: http.StatusOK,
			build: func() (http.Handler, func() int) {
				store := &guardedStore{checkpointedStore: &checkpointedStore{}}
				mux := http.NewServeMux()
				mux.HandleFunc("DELETE /documents/{doc_id}", DeleteHandler(slowGuardedStore{store}, nil, nil, WithLegacyReservations()))
				return mux, func() int { return store.guarded }
			}},
	}
	for _, rt := range routes {
		for name, wrap := range map[string]bool{"with ResponseDeadline": true, "server write timeout alone": false} {
			t.Run(rt.name+", "+name, func(t *testing.T) {
				h, committed := rt.build()
				// done orders the handler's writes before the reads below.
				done := make(chan struct{})
				var served http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					h.ServeHTTP(w, r)
				})
				if wrap {
					served = middleware.ResponseDeadline(served)
				}
				srv := httptest.NewUnstartedServer(served)
				srv.Config.ReadHeaderTimeout = time.Second
				srv.Config.ReadTimeout = committedReadTimeout
				srv.Config.WriteTimeout = committedWriteTimeout
				srv.Start()
				defer srv.Close()

				status, err := sendWithPause(t, srv, rt.method, rt.path, rt.contentType, rt.body, rt.pause)
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the handler did not return")
				}
				if wrap {
					require.NoError(t, err)
					require.Equal(t, rt.status, status)
				} else {
					require.Error(t, err, "the response is lost after the work took effect")
				}
				require.Equal(t, 1, committed(), "the request takes effect exactly once")
			})
		}
	}
}

func closedChannel() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
