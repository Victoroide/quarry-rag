package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type fileSignerFunc func(context.Context, string) (string, error)

func (f fileSignerFunc) PresignGet(ctx context.Context, key string) (string, error) {
	return f(ctx, key)
}

// guardedFiles serves a source only while the document is outside deletion.
type guardedFiles struct {
	domain.ChunkStore
	key     *string
	err     error
	guarded int
	plain   int
	ids     []domain.DocumentID
}

func (s *guardedFiles) WithDocumentFile(ctx context.Context, id domain.DocumentID, sign func(context.Context, string) error) (bool, error) {
	s.guarded++
	s.ids = append(s.ids, id)
	if s.err != nil || s.key == nil {
		return false, s.err
	}
	return true, sign(ctx, *s.key)
}

func (s *guardedFiles) GetDocumentS3Key(context.Context, domain.DocumentID) (*string, error) {
	s.plain++
	return s.key, nil
}

type unguardedFiles struct {
	domain.ChunkStore
	key *string
	ids *[]domain.DocumentID
}

func (s unguardedFiles) GetDocumentS3Key(_ context.Context, id domain.DocumentID) (*string, error) {
	if s.ids != nil {
		*s.ids = append(*s.ids, id)
	}
	return s.key, nil
}

func serveFile(t *testing.T, store domain.ChunkStore, signer FileSigner) *httptest.ResponseRecorder {
	t.Helper()
	return serveFileAt(t, deletionTestDocument, store, signer)
}

// serveFileAt requests the file route with the given spelling of the path ID.
func serveFileAt(t *testing.T, pathID string, store domain.ChunkStore, signer FileSigner) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/documents/file", http.NoBody)
	req.SetPathValue("doc_id", pathID)
	rec := httptest.NewRecorder()
	FileHandler(store, signer)(rec, req)
	return rec
}

func TestFileHandlerSignsInsideTheDeletionGuard(t *testing.T) {
	key := "documents/original.pdf"
	var signed []string
	store := &guardedFiles{key: &key}
	rec := serveFile(t, store, fileSignerFunc(func(_ context.Context, k string) (string, error) {
		signed = append(signed, k)
		return "signed-address", nil
	}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "signed-address")
	require.Equal(t, []string{key}, signed)
	require.Equal(t, 1, store.guarded)
	require.Zero(t, store.plain, "a guarded store must not be read outside its guard")
}

func TestFileHandlerMakesNoSignatureOnceDeletionBegan(t *testing.T) {
	store := &guardedFiles{}
	rec := serveFile(t, store, fileSignerFunc(func(context.Context, string) (string, error) {
		t.Error("signed the source of a document in deletion")
		return "", nil
	}))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestFileHandlerReportsLookupAndSigningFailures(t *testing.T) {
	key := "documents/original.pdf"
	lookup := serveFile(t, &guardedFiles{err: errors.New("database unavailable")}, fileSignerFunc(func(context.Context, string) (string, error) {
		return "", nil
	}))
	require.Equal(t, http.StatusInternalServerError, lookup.Code)
	require.Contains(t, lookup.Body.String(), "failed to look up document")
	signing := serveFile(t, &guardedFiles{key: &key}, fileSignerFunc(func(context.Context, string) (string, error) {
		return "", errors.New("credentials expired")
	}))
	require.Equal(t, http.StatusInternalServerError, signing.Code)
	require.Contains(t, signing.Body.String(), "failed to generate download URL")
	require.NotContains(t, signing.Body.String(), "credentials expired")
}

func TestFileHandlerKeepsTheLookupPathForPlainStores(t *testing.T) {
	key := "documents/original.pdf"
	signer := fileSignerFunc(func(_ context.Context, k string) (string, error) { return "address-for-" + k, nil })
	rec := serveFile(t, unguardedFiles{key: &key}, signer)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "address-for-"+key)
	require.Equal(t, http.StatusNotFound, serveFile(t, unguardedFiles{}, signer).Code)
	require.Equal(t, http.StatusNotFound, serveFile(t, unguardedFiles{key: &key}, nil).Code, "unconfigured file storage")
}

// documentIDSpellings lists spellings that uuid.Parse accepts for one UUID.
var documentIDSpellings = []string{
	deletionTestDocument,
	strings.ToUpper(deletionTestDocument),
	"{" + deletionTestDocument + "}",
	"urn:uuid:" + deletionTestDocument,
	"URN:UUID:" + strings.ToUpper(deletionTestDocument),
}

func TestFileHandlerLooksUpTheCanonicalID(t *testing.T) {
	key := "documents/original.pdf"
	signer := fileSignerFunc(func(context.Context, string) (string, error) { return "signed-address", nil })
	for _, spelling := range documentIDSpellings {
		t.Run(spelling, func(t *testing.T) {
			guarded := &guardedFiles{key: &key}
			rec := serveFileAt(t, spelling, guarded, signer)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []domain.DocumentID{deletionTestDocument}, guarded.ids, "guarded lookup")

			var plain []domain.DocumentID
			rec = serveFileAt(t, spelling, unguardedFiles{key: &key, ids: &plain}, signer)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []domain.DocumentID{deletionTestDocument}, plain, "plain lookup")
		})
	}
}

// FuzzPathDocumentID checks that any accepted spelling reaches handlers as the
// canonical lower-case UUID text, and that a refused one is a 400 validation.
func FuzzPathDocumentID(f *testing.F) {
	for _, seed := range append([]string{"", "not-a-uuid", "urn:uuid:", "{", "\x00"}, documentIDSpellings...) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, spelling string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/documents/id", http.NoBody)
		req.SetPathValue("doc_id", spelling)
		rec := httptest.NewRecorder()
		id, ok := pathDocumentID(rec, req)
		if !ok {
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "doc_id must be a valid UUID")
			return
		}
		canonical := id.String()
		require.Len(t, canonical, 36)
		require.Equal(t, strings.ToLower(canonical), canonical)
		reparsed, err := uuid.Parse(canonical)
		require.NoError(t, err)
		require.Equal(t, id, reparsed)
		require.Equal(t, http.StatusOK, rec.Code, "an accepted ID writes nothing")
	})
}

func TestFileHandlerRefusesAMalformedID(t *testing.T) {
	store := &guardedFiles{}
	rec := serveFileAt(t, "not-a-uuid", store, fileSignerFunc(func(context.Context, string) (string, error) { return "", nil }))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "doc_id must be a valid UUID")
	require.Zero(t, store.guarded+store.plain)
}

func TestFileHandlerAcceptsEveryUUIDSpellingOnPostgreSQL(t *testing.T) {
	client, err := postgres.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	require.NoError(t, client.RunMigrations(t.Context()))
	signer := fileSignerFunc(func(context.Context, string) (string, error) { return "signed-address", nil })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /documents/{doc_id}/file", FileHandler(client, signer))
	for _, spelling := range []string{deletionTestDocument, "{" + deletionTestDocument + "}", "urn:uuid:" + deletionTestDocument} {
		t.Run(spelling, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/documents/"+spelling+"/file", http.NoBody)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "no file stored for this document")
		})
	}
}

func TestScopedFileReportsASigningTimeLimit(t *testing.T) {
	owner := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	store := newScopedMockStore(owner)
	id, key := uuid.NewString(), "documents/report.pdf"
	store.docs[id] = &scopedMemoryEntry{owner: owner, s3Key: &key, summary: domain.DocumentSummary{ID: id, Status: "completed"}}
	audit := &auditMock{}
	signer := &expiringSignerSpy{err: fmt.Errorf("s3: presign failed: %w", context.DeadlineExceeded)}
	rec := serveScoped(FileHandler(store, signer, WithScopedFile(), WithFileAudit(audit)), http.MethodGet, "/documents/"+id+"/file", &owner, time.Now().Add(time.Minute))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.JSONEq(t, `{"error":"internal","message":"failed to generate download URL"}`, rec.Body.String())
	require.Len(t, audit.events, 1)
	require.Equal(t, "error", audit.events[0].Outcome)
	require.Equal(t, "presign_failed", audit.events[0].Reason)
}
