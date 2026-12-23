package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const readCallerDocument = "00000000-0000-4000-8000-000000000001"

// failingReads is a store whose every read of documents ends with err.
type failingReads struct {
	domain.ChunkStore
	err error
}

func (s failingReads) ListDocuments(context.Context) ([]domain.DocumentRef, error) {
	return nil, s.err
}

func (s failingReads) StreamDocuments(context.Context, func(domain.DocumentSummary) error) error {
	return s.err
}

func (s failingReads) ListDocumentsPage(context.Context, string, int) ([]domain.DocumentSummary, error) {
	return nil, s.err
}

func (s failingReads) GetDocumentSummary(context.Context, domain.DocumentID) (*domain.DocumentSummary, error) {
	return nil, s.err
}

// legacyFailingReads has only the original listing, which a store without
// document summaries offers.
type legacyFailingReads struct {
	domain.ChunkStore
	err error
}

func (s legacyFailingReads) ListDocuments(context.Context) ([]domain.DocumentRef, error) {
	return nil, s.err
}

func TestAReadWhoseCallerLeftIsNotLoggedAsAnError(t *testing.T) {
	endpoints := []struct {
		name  string
		serve func(*testing.T, context.Context, error) *httptest.ResponseRecorder
	}{
		{"the listing of every document", func(t *testing.T, ctx context.Context, err error) *httptest.ResponseRecorder {
			return serveRead(ctx, t, ListDocumentsHandler(failingReads{err: err}), "/documents", "")
		}},
		{"a page of documents", func(t *testing.T, ctx context.Context, err error) *httptest.ResponseRecorder {
			return serveRead(ctx, t, ListDocumentsHandler(failingReads{err: err}), "/documents?limit=1", "")
		}},
		{"the original listing", func(t *testing.T, ctx context.Context, err error) *httptest.ResponseRecorder {
			return serveRead(ctx, t, ListDocumentsHandler(legacyFailingReads{err: err}), "/documents", "")
		}},
		{"the status of a document", func(t *testing.T, ctx context.Context, err error) *httptest.ResponseRecorder {
			return serveRead(ctx, t, DocumentStatusHandler(failingReads{err: err}), "/documents/"+readCallerDocument, readCallerDocument)
		}},
		{"the lookup of a file", func(t *testing.T, ctx context.Context, err error) *httptest.ResponseRecorder {
			return serveRead(ctx, t, FileHandler(&guardedFiles{err: err}, fileSignerFunc(func(context.Context, string) (string, error) { return "", nil })), "/documents/file", readCallerDocument)
		}},
		{"the signing of a file address", func(t *testing.T, ctx context.Context, err error) *httptest.ResponseRecorder {
			key := "documents/original.pdf"
			return serveRead(ctx, t, FileHandler(&guardedFiles{key: &key}, fileSignerFunc(func(context.Context, string) (string, error) { return "", err })), "/documents/file", readCallerDocument)
		}},
	}
	for _, endpoint := range endpoints {
		for _, tc := range []struct {
			name  string
			ctx   func(context.Context) (context.Context, func())
			err   error
			level string
		}{
			{"the caller left", func(parent context.Context) (context.Context, func()) {
				ctx, cancel := context.WithCancelCause(parent)
				cancel(nil)
				return ctx, func() {}
			}, context.Canceled, "INFO"},
			{"the service stopped", func(parent context.Context) (context.Context, func()) {
				ctx, cancel := context.WithCancelCause(parent)
				cancel(errServiceStopping)
				return ctx, func() {}
			}, context.Canceled, "ERROR"},
			{"a call was canceled by the service", func(parent context.Context) (context.Context, func()) { return parent, func() {} }, context.Canceled, "ERROR"},
			{"the store failed", func(parent context.Context) (context.Context, func()) { return parent, func() {} }, errors.New("database unavailable"), "ERROR"},
			{"the store failed as the caller left", func(parent context.Context) (context.Context, func()) {
				ctx, cancel := context.WithCancelCause(parent)
				cancel(nil)
				return ctx, func() {}
			}, errors.New("database unavailable"), "ERROR"},
		} {
			t.Run(endpoint.name+": "+tc.name, func(t *testing.T) {
				logs := captureLeveledLogs(t)
				ctx, release := tc.ctx(t.Context())
				defer release()
				rec := endpoint.serve(t, ctx, tc.err)
				require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
				require.Equal(t, []string{tc.level}, logLevels(t, logs), logs.String())
			})
		}
	}
}

func serveRead(ctx context.Context, t *testing.T, h http.HandlerFunc, target, documentID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if documentID != "" {
		req.SetPathValue("doc_id", documentID)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestAScopedReadWhoseCallerLeftIsNotLoggedAsAnError(t *testing.T) {
	owner := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	endpoints := []struct {
		name   string
		handle func(*scopedMockStore, error) http.HandlerFunc
		target string
	}{
		{"a page of documents", func(s *scopedMockStore, err error) http.HandlerFunc {
			s.listErr = err
			return ListDocumentsHandler(s, WithScopedListing())
		}, "/documents?limit=1"},
		{"the status of a document", func(s *scopedMockStore, err error) http.HandlerFunc {
			s.statusErr = err
			return DocumentStatusHandler(s, WithScopedStatus())
		}, "/documents/" + readCallerDocument},
		{"the lookup of a file", func(s *scopedMockStore, err error) http.HandlerFunc {
			s.fileErr = err
			return FileHandler(s, &expiringSignerSpy{}, WithScopedFile())
		}, "/documents/" + readCallerDocument + "/file"},
		{"the signing of a file address", func(s *scopedMockStore, err error) http.HandlerFunc {
			key := "documents/original.pdf"
			s.docs[readCallerDocument] = &scopedMemoryEntry{owner: owner, s3Key: &key}
			return FileHandler(s, &expiringSignerSpy{err: err}, WithScopedFile())
		}, "/documents/" + readCallerDocument + "/file"},
	}
	for _, endpoint := range endpoints {
		for _, tc := range []struct {
			name  string
			end   func(cancel context.CancelCauseFunc)
			err   error
			level string
		}{
			{"the caller left", func(cancel context.CancelCauseFunc) { cancel(nil) }, context.Canceled, "INFO"},
			{"the service stopped", func(cancel context.CancelCauseFunc) { cancel(errServiceStopping) }, context.Canceled, "ERROR"},
			{"a call was canceled by the service", func(context.CancelCauseFunc) {}, context.Canceled, "ERROR"},
			{"the store failed", func(context.CancelCauseFunc) {}, errors.New("database unavailable"), "ERROR"},
			{"the store failed as the caller left", func(cancel context.CancelCauseFunc) { cancel(nil) }, errors.New("database unavailable"), "ERROR"},
		} {
			t.Run(endpoint.name+": "+tc.name, func(t *testing.T) {
				logs := captureLeveledLogs(t)
				store := newScopedMockStore(owner)
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				tc.end(cancel)
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, endpoint.target, http.NoBody)
				req.SetPathValue("doc_id", readCallerDocument)
				req = req.WithContext(middleware.ContextWithSubject(req.Context(), middleware.VerifiedSubject{Principal: owner, ExpiresAt: time.Now().Add(time.Minute)}))
				rec := httptest.NewRecorder()
				endpoint.handle(store, tc.err)(rec, req)
				require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
				require.Equal(t, []string{tc.level}, logLevels(t, logs), logs.String())
			})
		}
	}
}
