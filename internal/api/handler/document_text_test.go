package handler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// textStore answers with text, and with no document when text is nil.
type textStore struct {
	domain.ChunkStore
	text *domain.DocumentText
	err  error
	ids  []domain.DocumentID
}

func (s *textStore) ReadDocumentText(_ context.Context, id domain.DocumentID) (domain.DocumentText, bool, error) {
	s.ids = append(s.ids, id)
	if s.text == nil || s.err != nil {
		return domain.DocumentText{}, false, s.err
	}
	return *s.text, true, nil
}

func readText(ctx context.Context, cs domain.ChunkStore, method, id string, opts ...DocumentTextOption) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, "/documents/id/text", http.NoBody)
	req.SetPathValue("doc_id", id)
	rec := httptest.NewRecorder()
	DocumentTextHandler(cs, opts...)(rec, req)
	return rec
}

func TestDocumentTextAnswer(t *testing.T) {
	const text = "<script>\r\nπ\t\n"
	store := &textStore{text: &domain.DocumentText{Content: text, Incarnation: changedIncarnation}}
	for _, spelling := range []string{changedDocument, "{" + changedDocument + "}", "urn:uuid:" + changedDocument} {
		rec := readText(t.Context(), store, http.MethodGet, spelling, WithDocumentText(true))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, text, rec.Body.String())
		require.Equal(t, http.Header{
			"Content-Type":           {"text/plain; charset=utf-8"},
			"Content-Length":         {strconv.Itoa(len(text))},
			"Cache-Control":          {"private, no-store"},
			"X-Content-Type-Options": {"nosniff"},
			"Etag":                   {fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(text)))},
			"X-Document-Incarnation": {changedIncarnation},
		}, rec.Header())
	}
	require.Equal(t, []domain.DocumentID{changedDocument, changedDocument, changedDocument}, store.ids)
}

func TestDocumentTextIsOffWithoutTheSetting(t *testing.T) {
	store := &textStore{text: &domain.DocumentText{Content: privateValue}}
	for _, opts := range [][]DocumentTextOption{nil, {WithDocumentText(false)}} {
		rec := readText(t.Context(), store, http.MethodGet, changedDocument, opts...)
		require.Equal(t, http.StatusForbidden, rec.Code)
		requireErrorBody(t, rec.Body.String(), "forbidden", textDisabledMessage)
	}
	require.Empty(t, store.ids)
}

func TestDocumentTextFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		store         domain.ChunkStore
		id            string
		status        int
		code, message string
	}{
		"malformed ID":  {&textStore{}, "x", http.StatusBadRequest, "validation", "doc_id must be a valid UUID"},
		"no document":   {&textStore{}, changedDocument, http.StatusNotFound, "not_found", "document not found"},
		"store failure": {&textStore{err: errors.New(privateValue)}, changedDocument, http.StatusInternalServerError, "internal", "failed to look up document"},
		"plain store":   {&changeStore{}, changedDocument, http.StatusServiceUnavailable, "unavailable", "stored text is unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := readText(t.Context(), tc.store, http.MethodGet, tc.id, WithDocumentText(true))
			require.Equal(t, tc.status, rec.Code)
			requireErrorBody(t, rec.Body.String(), tc.code, tc.message)
			require.Empty(t, rec.Header().Get("ETag"))
		})
	}
}

func TestDocumentTextIsRefusedWithGrants(t *testing.T) {
	store, audit := &textStore{text: &domain.DocumentText{Content: privateValue}}, &auditMock{}
	principal := domain.Principal{TenantID: uuid.NewString(), ID: uuid.NewString()}
	ask := func(expires time.Time, enabled bool) *httptest.ResponseRecorder {
		ctx := middleware.ContextWithSubject(t.Context(), middleware.VerifiedSubject{Principal: principal, ExpiresAt: expires})
		return readText(ctx, store, http.MethodGet, changedDocument, WithDocumentText(enabled), WithoutScopedText(audit))
	}
	event := domain.SecurityAuditEvent{TenantID: principal.TenantID, PrincipalID: principal.ID, Action: "file_sign", Outcome: "deny",
		Reason: "text_unsupported", DocumentID: changedDocument}
	for _, enabled := range []bool{false, true} {
		audit.events = nil
		rec := ask(time.Now().Add(time.Hour), enabled)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		requirePrivate(t, rec)
		requireErrorBody(t, rec.Body.String(), "validation", textGrantsMessage)
		require.Equal(t, []domain.SecurityAuditEvent{event}, audit.events)
	}
	require.Equal(t, http.StatusUnauthorized, ask(time.Now().Add(-time.Hour), true).Code)
	require.Equal(t, "credential_expired", audit.events[len(audit.events)-1].Reason)
	require.Empty(t, store.ids)
}
