package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// credentialLifetime and leaveAfter pass on the clock of a synctest bubble. The
// lifetime ends before the limit of every wait it is tested with.
const (
	credentialLifetime = 4 * time.Second
	leaveAfter         = time.Second
)

// runInBubble runs a subtest whose clock moves only while every goroutine waits.
func runInBubble(t *testing.T, name string, test func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Helper()
		synctest.Test(t, test)
	})
}

var credentialDenied = auditPair{"deny", "credential_expired"}

// waitingStore answers from its call number waitAt on only when the request
// context ends, as a database under load does.
type waitingStore struct {
	*scopedMockStore
	waitAt, calls int
}

func (s *waitingStore) wait(ctx context.Context) error {
	s.calls++
	if s.calls < s.waitAt {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *waitingStore) ListScopedDocumentsPage(ctx context.Context, p domain.Principal, after string, limit int, collection string, incarnation bool) (domain.ScopedDocumentPage, error) {
	if err := s.wait(ctx); err != nil {
		return domain.ScopedDocumentPage{}, err
	}
	return s.scopedMockStore.ListScopedDocumentsPage(ctx, p, after, limit, collection, incarnation)
}

func (s *waitingStore) GetScopedDocumentSummary(ctx context.Context, p domain.Principal, id domain.DocumentID, incarnation bool) (domain.ScopedDocumentSummary, error) {
	if err := s.wait(ctx); err != nil {
		return domain.ScopedDocumentSummary{}, err
	}
	return s.scopedMockStore.GetScopedDocumentSummary(ctx, p, id, incarnation)
}

func (s *waitingStore) ScopedPolicyState(ctx context.Context, p domain.Principal) (domain.ScopedPolicyState, error) {
	if err := s.wait(ctx); err != nil {
		return domain.ScopedPolicyState{}, err
	}
	return s.scopedMockStore.ScopedPolicyState(ctx, p)
}

func (s *waitingStore) WithScopedDocumentFile(ctx context.Context, p domain.Principal, id domain.DocumentID, sign func(context.Context, string) error) (domain.ScopedFileResult, error) {
	if err := s.wait(ctx); err != nil {
		return domain.ScopedFileResult{}, err
	}
	return s.scopedMockStore.WithScopedDocumentFile(ctx, p, id, sign)
}

// waitingAudit accepts each allow record only when the request context ends.
type waitingAudit struct {
	auditMock
	ended <-chan struct{}
}

func (a *waitingAudit) RecordSecurityAudit(ctx context.Context, event domain.SecurityAuditEvent) error {
	if event.Outcome == "allow" {
		<-a.ended
	}
	return a.auditMock.RecordSecurityAudit(ctx, event)
}

// waitingWriter ends each body write only when the request context ends.
type waitingWriter struct {
	*httptest.ResponseRecorder
	ended <-chan struct{}
}

func (w *waitingWriter) Write(p []byte) (int, error) {
	<-w.ended
	return w.ResponseRecorder.Write(p)
}

func scopedDocuments(count int) (store *scopedMockStore, owner domain.Principal, id string) {
	owner = domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	store = newScopedMockStore(owner)
	for range count {
		id = uuid.NewString()
		key := "sources/" + id
		store.docs[id] = &scopedMemoryEntry{owner: owner, s3Key: &key,
			summary: domain.DocumentSummary{ID: id, Incarnation: uuid.NewString(), Status: "completed"}}
	}
	return store, owner, id
}

// boundedRequest carries the subject and ends with its credential, as the
// subject middleware makes it.
func boundedRequest(ctx context.Context, target, id string, principal domain.Principal, expires time.Time) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(ctx, expires)
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	r.SetPathValue("doc_id", id)
	return r.WithContext(middleware.ContextWithSubject(ctx, middleware.VerifiedSubject{Principal: principal, ExpiresAt: expires})), cancel
}

type documentRoute struct {
	name, target string
	waitAt       int
	handler      func(domain.ChunkStore, domain.SecurityAuditRecorder) http.HandlerFunc
}

func documentRoutes(id string) []documentRoute {
	list := func(cs domain.ChunkStore, audit domain.SecurityAuditRecorder) http.HandlerFunc {
		return ListDocumentsHandler(cs, WithScopedListing(), WithListingAudit(audit))
	}
	status := func(cs domain.ChunkStore, audit domain.SecurityAuditRecorder) http.HandlerFunc {
		return DocumentStatusHandler(cs, WithScopedStatus(), WithStatusAudit(audit))
	}
	file := func(cs domain.ChunkStore, audit domain.SecurityAuditRecorder) http.HandlerFunc {
		return FileHandler(cs, &expiringSignerSpy{}, WithScopedFile(), WithFileAudit(audit))
	}
	return []documentRoute{
		{"page", "/documents?limit=10", 1, list},
		{"page policy", "/documents?limit=10", 2, list},
		{"listing", "/documents", 1, list},
		{"listing policy", "/documents", 2, list},
		{"status", "/documents/" + id, 1, status},
		{"status policy", "/documents/" + id, 2, status},
		{"file", "/documents/" + id + "/file", 1, file},
	}
}

func TestDocumentReadsReportACredentialThatExpiresInTheStore(t *testing.T) {
	store, owner, id := scopedDocuments(1)
	for _, route := range documentRoutes(id) {
		runInBubble(t, route.name, func(t *testing.T) {
			audit := &auditMock{}
			r, cancel := boundedRequest(t.Context(), route.target, id, owner, time.Now().Add(credentialLifetime))
			defer cancel()
			rec := httptest.NewRecorder()
			route.handler(&waitingStore{scopedMockStore: store, waitAt: route.waitAt}, audit)(rec, r)
			require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			requireErrorBody(t, rec.Body.String(), "unauthorized", "invalid or missing credentials")
			require.Equal(t, []auditPair{credentialDenied}, audit.pairs())
		})
	}
}

// A store failure while the credential is valid, and a client that leaves, are
// not a denial.
func TestDocumentReadsKeepOtherStoreFailures(t *testing.T) {
	store, owner, id := scopedDocuments(1)
	for _, route := range documentRoutes(id) {
		runInBubble(t, route.name+"/store timeout", func(t *testing.T) {
			failing, _, _ := scopedDocuments(0)
			failing.active[owner.ID] = true
			failing.listErr, failing.statusErr, failing.fileErr = context.DeadlineExceeded, context.DeadlineExceeded, context.DeadlineExceeded
			audit := &auditMock{}
			r, cancel := boundedRequest(t.Context(), route.target, id, owner, time.Now().Add(time.Hour))
			defer cancel()
			rec := httptest.NewRecorder()
			route.handler(failing, audit)(rec, r)
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.Len(t, audit.pairs(), 1)
			require.Equal(t, "error", audit.pairs()[0].outcome)
		})
		runInBubble(t, route.name+"/client left", func(t *testing.T) {
			audit := &auditMock{}
			r, cancel := boundedRequest(t.Context(), route.target, id, owner, time.Now().Add(time.Hour))
			time.AfterFunc(leaveAfter, cancel)
			route.handler(&waitingStore{scopedMockStore: store, waitAt: route.waitAt}, audit)(httptest.NewRecorder(), r)
			for _, pair := range audit.pairs() {
				require.NotEqual(t, "deny", pair.outcome)
			}
		})
	}
}

func TestFileReportsACredentialThatExpiresWhileSigning(t *testing.T) {
	synctest.Test(t, testFileSigningExpiry)
}

func testFileSigningExpiry(t *testing.T) {
	t.Helper()
	store, owner, id := scopedDocuments(1)
	audit := &auditMock{}
	r, cancel := boundedRequest(t.Context(), "/documents/"+id+"/file", id, owner, time.Now().Add(credentialLifetime))
	defer cancel()
	rec := httptest.NewRecorder()
	FileHandler(store, waitingSigner{}, WithScopedFile(), WithFileAudit(audit))(rec, r)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	requireErrorBody(t, rec.Body.String(), "unauthorized", "invalid or missing credentials")
	require.Equal(t, []auditPair{credentialDenied}, audit.pairs())
}

type waitingSigner struct{}

func (waitingSigner) PresignGet(context.Context, string) (string, error) {
	return "", errors.New("unbounded address")
}

func (waitingSigner) PresignGetWithTTL(ctx context.Context, _ string, _ time.Duration) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestListingReportsACredentialThatExpiresBeforeTheFirstByte(t *testing.T) {
	for _, count := range []int{0, 1} {
		for _, target := range []string{"/documents", "/documents?limit=10", "/documents/"} {
			if count == 0 && target == "/documents/" {
				continue
			}
			runInBubble(t, fmt.Sprintf("%s with %d documents", target, count), func(t *testing.T) {
				store, owner, id := scopedDocuments(count)
				if target == "/documents/" {
					target += id
				}
				r, cancel := boundedRequest(t.Context(), target, id, owner, time.Now().Add(credentialLifetime))
				defer cancel()
				audit := &waitingAudit{ended: r.Context().Done()}
				handler := ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit))
				if strings.HasPrefix(target, "/documents/") {
					handler = DocumentStatusHandler(store, WithScopedStatus(), WithStatusAudit(audit))
				}
				rec := httptest.NewRecorder()
				handler(rec, r)
				require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
				requireErrorBody(t, rec.Body.String(), "unauthorized", "invalid or missing credentials")
				require.Equal(t, []auditPair{allowed, credentialDenied}, audit.pairs())
			})
		}
	}
}

// A time limit of the route is not the end of the credential.
func TestListingKeepsAnotherTimeLimitApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, owner, _ := scopedDocuments(1)
		limited, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		r, cancel := boundedRequest(limited, "/documents", "", owner, time.Now().Add(time.Hour))
		defer cancel()
		audit := &waitingAudit{ended: r.Context().Done()}
		rec := httptest.NewRecorder()
		ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit))(rec, r)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		require.Equal(t, []auditPair{allowed, {"error", "internal"}}, audit.pairs())
	})
}

// The status is already sent, so the unfinished JSON document is the signal.
func TestListingRecordsOneDenialWhenTheCredentialExpiresAfterTheFirstByte(t *testing.T) {
	runInBubble(t, "next page", func(t *testing.T) {
		store, owner, _ := scopedDocuments(2)
		audit := &auditMock{}
		r, cancel := boundedRequest(t.Context(), "/documents", "", owner, time.Now().Add(credentialLifetime))
		defer cancel()
		rec := httptest.NewRecorder()
		ListDocumentsHandler(&waitingStore{scopedMockStore: store, waitAt: 3}, WithScopedListing(), WithListingAudit(audit), withScopedStreamBatchSize(1))(rec, r)
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), `"count"`)
		require.NotContains(t, rec.Body.String(), "unauthorized", "no error body follows a started listing")
		require.Equal(t, []auditPair{allowed, credentialDenied}, audit.pairs())
	})
	for _, count := range []int{1, 2} {
		runInBubble(t, "while writing", func(t *testing.T) {
			store, owner, _ := scopedDocuments(count)
			audit := &auditMock{}
			r, cancel := boundedRequest(t.Context(), "/documents", "", owner, time.Now().Add(credentialLifetime))
			defer cancel()
			rec := &waitingWriter{ResponseRecorder: httptest.NewRecorder(), ended: r.Context().Done()}
			ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit))(rec, r)
			require.Equal(t, http.StatusOK, rec.Code)
			require.NotContains(t, rec.Body.String(), `"count"`)
			require.NotContains(t, rec.Body.String(), "unauthorized", "no error body follows a started listing")
			require.Equal(t, []auditPair{allowed, credentialDenied}, audit.pairs())
		})
	}
	runInBubble(t, "client left", func(t *testing.T) {
		store, owner, _ := scopedDocuments(2)
		audit := &auditMock{}
		r, cancel := boundedRequest(t.Context(), "/documents", "", owner, time.Now().Add(time.Hour))
		time.AfterFunc(leaveAfter, cancel)
		rec := &waitingWriter{ResponseRecorder: httptest.NewRecorder(), ended: r.Context().Done()}
		ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit))(rec, r)
		require.Equal(t, []auditPair{allowed}, audit.pairs())
	})
}

// waitingOwnedStore decides an upload only when the request context ends.
type waitingOwnedStore struct{ *ownedStore }

func (waitingOwnedStore) AuthorizeOwnedIngest(ctx context.Context, _ domain.Principal, _ string, _ domain.DocumentID) (domain.OwnedTarget, error) {
	<-ctx.Done()
	return domain.OwnedTarget{}, ctx.Err()
}

// lateOwnedStore allows an upload just as the request context ends.
type lateOwnedStore struct{ *ownedStore }

func (s lateOwnedStore) AuthorizeOwnedIngest(ctx context.Context, p domain.Principal, collection string, id domain.DocumentID) (domain.OwnedTarget, error) {
	<-ctx.Done()
	return s.ownedStore.AuthorizeOwnedIngest(ctx, p, collection, id)
}

// uploadStep is a step of an upload that waits until the request context ends.
type uploadStep struct {
	name    string
	prepare func(*testing.T, *ownedHarness, domain.SecurityAuditRecorder) *http.Request
	left    int
}

type waitingObjects struct{ *ownedObjects }

func (waitingObjects) Upload(ctx context.Context, _, _, _ string, _ extractor.FileType, _ io.Reader) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// waitingExtractor reports its own error, as the sandbox does.
func waitingExtractor(ctx context.Context, _ extractor.FileType, _ []byte) (string, error) {
	<-ctx.Done()
	return "", extractor.ErrExtractionTimeout
}

func uploadSteps() []uploadStep {
	build := func(h *ownedHarness, store domain.ChunkStore, objects ObjectStore, audit domain.SecurityAuditRecorder, opts ...IngestOption) {
		h.handler = IngestHandler(nil, store, objects, 1<<20, append([]IngestOption{WithOwnedIngestion(),
			WithContentDedup(domain.ContentDedupOff), textExtractor(h), WithIngestAudit(audit)}, opts...)...)
	}
	pdf := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	return []uploadStep{
		{"authorization", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			build(h, waitingOwnedStore{h.store}, h.objects, audit)
			return ownedJSON(t, `{"content":"`+ownedBody+`"}`)
		}, http.StatusServiceUnavailable},
		{"room for a JSON body", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			require.True(t, ingestValues.TryAcquire(maxIngestValueBytes))
			t.Cleanup(func() { ingestValues.Release(maxIngestValueBytes) })
			build(h, h.store, h.objects, audit)
			return ownedJSON(t, `{"content":"`+ownedBody+`"}`)
		}, http.StatusServiceUnavailable},
		{"upload slot", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			limiter := extractor.NewLimiter(1, time.Hour)
			release, err := limiter.Acquire(t.Context())
			require.NoError(t, err)
			t.Cleanup(release)
			build(h, h.store, h.objects, audit, WithUploadLimiter(limiter))
			return ownedUpload(t, false, []byte(ownedBody))
		}, http.StatusServiceUnavailable},
		{"file type detection", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			build(h, lateOwnedStore{h.store}, h.objects, audit)
			return ownedUpload(t, false, []byte(ownedBody))
		}, http.StatusUnprocessableEntity},
		{"extraction", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			build(h, h.store, h.objects, audit, WithExtractor(waitingExtractor))
			return ownedUploadFile(t, false, "register.pdf", pdf)
		}, http.StatusUnprocessableEntity},
		{"extraction for an existing PDF", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			id := uuid.NewString()
			h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
			h.store.results = []domain.AcceptOutcome{domain.AcceptNeedsPDFText}
			build(h, h.store, h.objects, audit, WithExtractor(waitingExtractor), WithMixedPDFOCR(inspectOwnedTestPDF))
			return ownedUploadFile(t, false, "register.pdf", pdf, uploadPart{"document_id", id})
		}, http.StatusUnprocessableEntity},
		{"source storage", func(t *testing.T, h *ownedHarness, audit domain.SecurityAuditRecorder) *http.Request {
			t.Helper()
			build(h, h.store, waitingObjects{h.objects}, audit)
			return ownedUpload(t, false, []byte(ownedBody))
		}, http.StatusServiceUnavailable},
	}
}

func TestOwnedIngestReportsACredentialThatExpires(t *testing.T) {
	for _, step := range uploadSteps() {
		runInBubble(t, step.name, func(t *testing.T) {
			audit := &auditMock{}
			h := newOwnedHarness(t)
			r := step.prepare(t, h, audit)
			expires := time.Now().Add(credentialLifetime)
			ctx, cancel := context.WithDeadline(r.Context(), expires)
			defer cancel()
			rec := h.serveAs(r.WithContext(ctx), h.principal, expires)
			require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			requireErrorBody(t, rec.Body.String(), "unauthorized", "invalid or missing credentials")
			require.Empty(t, rec.Header().Get("Retry-After"))
			require.Equal(t, []auditPair{credentialDenied}, audit.pairs())
		})
		runInBubble(t, step.name+"/client left", func(t *testing.T) {
			audit := &auditMock{}
			h := newOwnedHarness(t)
			r := step.prepare(t, h, audit)
			ctx, cancel := context.WithCancel(r.Context())
			time.AfterFunc(leaveAfter, cancel)
			rec := h.serveAs(r.WithContext(ctx), h.principal, time.Now().Add(time.Hour))
			require.Equal(t, step.left, rec.Code, rec.Body.String())
			for _, pair := range audit.pairs() {
				require.NotEqual(t, "deny", pair.outcome)
			}
		})
	}
}

// A document that takes too long to parse is not a credential problem.
func TestOwnedIngestKeepsAnExtractionTimeout(t *testing.T) {
	audit := &auditMock{}
	h := newOwnedHarness(t, WithIngestAudit(audit), WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) {
		return "", extractor.ErrExtractionTimeout
	}))
	pdf := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	rec := h.serve(ownedUploadFile(t, false, "register.pdf", pdf))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "timeout")
	require.Empty(t, audit.pairs())
}

// waitingAuthority answers the numbered read of the principal's state only when
// the request context ends.
type waitingAuthority struct {
	*grantWorld
	waitAt, calls int
}

func (a *waitingAuthority) ReadState(ctx context.Context, p domain.Principal) (domain.ReadState, error) {
	a.calls++
	if a.calls == a.waitAt {
		<-ctx.Done()
		return domain.ReadState{}, ctx.Err()
	}
	return a.grantWorld.ReadState(ctx, p)
}

func waitingRig(t *testing.T, waitAt int, timeout time.Duration) (*grantRig, *auditMock) {
	t.Helper()
	audit := &auditMock{}
	rig := newGrantRigWith(t, domain.GrantScopeRelation, func(cfg *config.Config) { cfg.QueryTimeout = timeout }, nil,
		func(w *grantWorld) domain.ReadAuthority { return &waitingAuthority{grantWorld: w, waitAt: waitAt} }, WithQueryAudit(audit))
	return rig, audit
}

func TestQueryReportsACredentialThatExpiresInTheLastCheck(t *testing.T) {
	runInBubble(t, "json", func(t *testing.T) {
		rig, audit := waitingRig(t, 1, time.Minute)
		rec := rig.serveWith(t, userA1, evidenceQuery, acceptJSON, time.Now().Add(credentialLifetime))
		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		requireErrorBody(t, rec.Body.String(), "unauthorized", "invalid or missing credentials")
		require.Equal(t, []auditPair{allowed, credentialDenied}, audit.pairs())
	})
	runInBubble(t, "stream", func(t *testing.T) {
		rig, audit := waitingRig(t, 2, time.Minute)
		rec := rig.serveWith(t, userA1, evidenceQuery, acceptSSE, time.Now().Add(credentialLifetime))
		requireStreamEnd(t, rec, "unauthorized", "invalid or missing credentials")
		require.Equal(t, []auditPair{allowed, credentialDenied}, audit.pairs())
	})
	runInBubble(t, "stream, query timeout", func(t *testing.T) {
		rig, audit := waitingRig(t, 2, credentialLifetime)
		rec := rig.serve(t, userA1, evidenceQuery, acceptSSE)
		requireStreamEnd(t, rec, "timeout", "query processing timed out")
		require.Equal(t, []auditPair{allowed}, audit.pairs())
	})
	runInBubble(t, "stream, client left", func(t *testing.T) {
		rig, audit := waitingRig(t, 2, time.Minute)
		r, cancel := rig.request(t.Context(), userA1, evidenceQuery, acceptSSE, time.Time{})
		time.AfterFunc(leaveAfter, cancel)
		rec := httptest.NewRecorder()
		rig.handler(rec, r)
		require.Len(t, recordedEvents(t, rec.Body.String()), 1)
		require.Equal(t, []auditPair{allowed}, audit.pairs())
	})
}

func TestQueryReportsACredentialThatExpiresInTheQueue(t *testing.T) {
	for _, accept := range []string{acceptJSON, acceptSSE} {
		runInBubble(t, accept, func(t *testing.T) {
			audit := &auditMock{}
			rig := newGrantRigWith(t, domain.GrantScopeRelation, func(cfg *config.Config) { cfg.QueryConcurrency = 1 }, nil, nil, WithQueryAudit(audit))
			entered, release := make(chan struct{}), make(chan struct{})
			rig.w.onCheck = func(kind string, n int) {
				if kind == "state" && n == 1 {
					close(entered)
					<-release
				}
			}
			first := make(chan int, 1)
			r, cancel := rig.request(t.Context(), userA1, evidenceQuery, acceptJSON, time.Time{})
			go func() {
				rec := httptest.NewRecorder()
				rig.handler(rec, r)
				first <- rec.Code
			}()
			<-entered
			rec := rig.serveWith(t, userA1, evidenceQuery, accept, time.Now().Add(credentialLifetime))
			close(release)
			require.Equal(t, http.StatusOK, <-first)
			cancel()
			require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			requireErrorBody(t, rec.Body.String(), "unauthorized", "invalid or missing credentials")
			require.Equal(t, []auditPair{allowed, credentialDenied}, audit.pairs())
		})
	}
}

// Service mode has no credential that can expire.
func TestServiceQueryKeepsTheTimeoutOfAnEndedRequest(t *testing.T) {
	cfg := streamQueryConfig()
	w := newGrantWorld()
	ret := retriever.NewRetriever(&grantStore{w: w, kind: domain.GrantScopeRelation}, &grantEmbedder{w: w}, .7, 10)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	rec := httptest.NewRecorder()
	QueryHandler(ret, llm.NewAmbassador(cfg), cfg, nil)(rec, streamQueryRequest(ctx, evidenceQuery))
	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	requireErrorBody(t, rec.Body.String(), "timeout", "query processing timed out")
}
