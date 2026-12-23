package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const trustServiceToken = "fixture-service"

// trustGate serves handlers behind the real subject gate and a trust file that
// a test can replace while a request runs.
type trustGate struct {
	t             *testing.T
	path, token   string
	signing, next jose.JSONWebKey
	verifier      *subjectauth.Verifier
	principal     domain.Principal
	audit         *auditMock
}

// trustKeys generates the two signing keys once, because that is slow.
var trustKeys = sync.OnceValues(func() (keys [2]*rsa.PrivateKey, err error) {
	for i := range keys {
		if keys[i], err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			return keys, err
		}
	}
	return keys, nil
})

type principalLookup domain.Principal

func (p principalLookup) ResolvePrincipal(context.Context, string, string) (domain.Principal, bool, error) {
	return domain.Principal(p), true, nil
}

func newTrustGate(t *testing.T, principal domain.Principal) *trustGate {
	t.Helper()
	keys, err := trustKeys()
	require.NoError(t, err)
	key, other := keys[0], keys[1]
	g := &trustGate{
		t: t, path: filepath.Join(t.TempDir(), "trust.json"), principal: principal, audit: &auditMock{},
		signing: jose.JSONWebKey{Key: key.Public(), KeyID: "first"}, next: jose.JSONWebKey{Key: other.Public(), KeyID: "second"},
	}
	g.publish(g.signing)
	issuer := (&url.URL{Scheme: "https", Host: "issuer.example"}).String()
	g.verifier, err = subjectauth.NewVerifier(issuer, "quarry", g.path)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", g.signing.KeyID))
	require.NoError(t, err)
	now := time.Now()
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "aud": "quarry", "sub": "fixture-subject", "client_id": "fixture-app", "jti": "fixture-token",
		"iat": now.Unix(), "exp": now.Add(2 * time.Minute).Unix(),
	})
	require.NoError(t, err)
	signed, err := signer.Sign(claims)
	require.NoError(t, err)
	g.token, err = signed.CompactSerialize()
	require.NoError(t, err)
	return g
}

func (g *trustGate) publish(keys ...jose.JSONWebKey) {
	g.t.Helper()
	data, err := json.Marshal(map[string]any{"expires_at": time.Now().Add(time.Hour), "keys": keys})
	require.NoError(g.t, err)
	require.NoError(g.t, os.WriteFile(g.path+".new", data, 0o600))
	require.NoError(g.t, os.Rename(g.path+".new", g.path))
}

func (g *trustGate) serve(next http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
	r.Header.Set("X-Service-Token", trustServiceToken)
	r.Header.Set("Authorization", "Bearer "+g.token)
	rec := httptest.NewRecorder()
	middleware.RequireSubjectWithAudit([]string{trustServiceToken}, g.verifier, principalLookup(g.principal), g.audit, next)(rec, r)
	return rec
}

// refusals returns the recorded events that are not an allow decision.
func (g *trustGate) refusals() []domain.SecurityAuditEvent {
	g.audit.mu.Lock()
	defer g.audit.mu.Unlock()
	var events []domain.SecurityAuditEvent
	for _, event := range g.audit.events {
		if event.Outcome != "allow" {
			events = append(events, event)
		}
	}
	return events
}

type trustChange struct {
	name    string
	apply   func(*trustGate)
	status  int // zero when the request must finish as if nothing had changed
	body    string
	outcome string
	reason  string
}

var trustChanges = []trustChange{
	{
		name: "key removed", apply: func(g *trustGate) { g.publish(g.next) }, status: http.StatusUnauthorized,
		body: `{"error":"unauthorized","message":"invalid or missing credentials"}`, outcome: "deny", reason: "trust_check_failed",
	},
	{
		name: "file missing", apply: func(g *trustGate) { require.NoError(g.t, os.Remove(g.path)) }, status: http.StatusServiceUnavailable,
		body: `{"error":"unavailable","message":"authorization unavailable"}`, outcome: "error", reason: "trust_check_unavailable",
	},
	{name: "rotation with overlap", apply: func(g *trustGate) { g.publish(g.signing, g.next) }},
}

// requireRefusal checks the one recorded refusal, or that there is none.
func (c trustChange) requireRefusal(t *testing.T, g *trustGate, action string) {
	t.Helper()
	events := g.refusals()
	if c.status == 0 {
		require.Empty(t, events)
		return
	}
	require.Len(t, events, 1)
	require.Equal(t, []string{action, c.outcome, c.reason}, []string{events[0].Action, events[0].Outcome, events[0].Reason})
	require.Equal(t, []string{g.principal.TenantID, g.principal.ID}, []string{events[0].TenantID, events[0].PrincipalID})
}

// requireAnswer checks the refusal, or the released answer with its content.
func (c trustChange) requireAnswer(t *testing.T, rec *httptest.ResponseRecorder, content string) {
	t.Helper()
	if c.status == 0 {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), content)
		return
	}
	require.Equal(t, c.status, rec.Code, rec.Body.String())
	require.JSONEq(t, c.body, rec.Body.String())
}

func forEachTrustChange(t *testing.T, run func(t *testing.T, change trustChange, g *trustGate)) {
	t.Helper()
	for _, change := range trustChanges {
		t.Run(change.name, func(t *testing.T) {
			run(t, change, newTrustGate(t, domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}))
		})
	}
}

func trustedDocuments(g *trustGate, ids ...string) *scopedMockStore {
	store := newScopedMockStore(g.principal)
	now := time.Now()
	for _, id := range ids {
		key := "documents/" + id
		store.docs[id] = &scopedMemoryEntry{
			owner: g.principal, s3Key: &key,
			summary: domain.DocumentSummary{ID: id, Incarnation: uuid.NewString(), Status: "completed", CreatedAt: now, UpdatedAt: now},
		}
	}
	return store
}

func scopedRequest(t *testing.T, method, target, docID string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
	r.SetPathValue("doc_id", docID)
	return r
}

func TestScopedStreamRechecksTrustBeforeEachPage(t *testing.T) {
	const first, second, third = "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000012", "00000000-0000-4000-8000-000000000013"
	forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
		store := trustedDocuments(g, first, second, third)
		pages := 0
		store.beforePolicy = func() {
			pages++
			if pages == 2 {
				change.apply(g)
			}
		}
		rec := g.serve(ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(g.audit), withScopedStreamBatchSize(1)),
			scopedRequest(t, http.MethodGet, "/documents", ""))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), first)
		if change.status == 0 {
			require.Contains(t, rec.Body.String(), third)
			require.Contains(t, rec.Body.String(), `"count":3`)
		} else {
			require.NotContains(t, rec.Body.String(), second)
			require.NotContains(t, rec.Body.String(), `"count"`)
			require.Equal(t, 2, pages)
		}
		change.requireRefusal(t, g, "document_list")
	})
}

func TestScopedAnswersRecheckTrustBeforeRelease(t *testing.T) {
	id := uuid.NewString()
	for _, route := range []struct {
		name, target, action string
		handler              func(*trustGate, *scopedMockStore) http.HandlerFunc
	}{
		{"stream", "/documents", "document_list", func(g *trustGate, store *scopedMockStore) http.HandlerFunc {
			return ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(g.audit))
		}},
		{"page", "/documents?limit=1", "document_list", func(g *trustGate, store *scopedMockStore) http.HandlerFunc {
			return ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(g.audit))
		}},
		{"status", "/documents/" + id, "document_status", func(g *trustGate, store *scopedMockStore) http.HandlerFunc {
			return DocumentStatusHandler(store, WithScopedStatus(), WithStatusAudit(g.audit))
		}},
	} {
		t.Run(route.name, func(t *testing.T) {
			forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
				store := trustedDocuments(g, id)
				store.beforePolicy = func() { change.apply(g) }
				rec := g.serve(route.handler(g, store), scopedRequest(t, http.MethodGet, route.target, id))
				change.requireAnswer(t, rec, id)
				change.requireRefusal(t, g, route.action)
				require.Len(t, g.audit.events, 1, "a refused answer has no allow record")
			})
		})
	}
}

// changingAudit applies a trust change while an allow decision is recorded.
type changingAudit struct {
	*auditMock
	change func()
}

func (a *changingAudit) RecordSecurityAudit(ctx context.Context, event domain.SecurityAuditEvent) error {
	if event.Outcome == "allow" {
		a.change()
	}
	return a.auditMock.RecordSecurityAudit(ctx, event)
}

func TestScopedAnswersRecheckTrustAfterTheAllowRecord(t *testing.T) {
	id := uuid.NewString()
	for _, route := range []struct {
		name, target, action string
		handler              func(*scopedMockStore, domain.SecurityAuditRecorder) http.HandlerFunc
	}{
		{"stream", "/documents", "document_list", func(store *scopedMockStore, audit domain.SecurityAuditRecorder) http.HandlerFunc {
			return ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit))
		}},
		{"page", "/documents?limit=1", "document_list", func(store *scopedMockStore, audit domain.SecurityAuditRecorder) http.HandlerFunc {
			return ListDocumentsHandler(store, WithScopedListing(), WithListingAudit(audit))
		}},
		{"status", "/documents/" + id, "document_status", func(store *scopedMockStore, audit domain.SecurityAuditRecorder) http.HandlerFunc {
			return DocumentStatusHandler(store, WithScopedStatus(), WithStatusAudit(audit))
		}},
	} {
		t.Run(route.name, func(t *testing.T) {
			forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
				audit := &changingAudit{g.audit, func() { change.apply(g) }}
				rec := g.serve(route.handler(trustedDocuments(g, id), audit), scopedRequest(t, http.MethodGet, route.target, id))
				change.requireAnswer(t, rec, id)
				change.requireRefusal(t, g, route.action)
			})
		})
	}
}

// changingSigner applies a trust change while the address is signed.
type changingSigner struct {
	*expiringSignerSpy
	change func()
}

func (s *changingSigner) PresignGetWithTTL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	s.change()
	return s.expiringSignerSpy.PresignGetWithTTL(ctx, key, ttl)
}

func TestScopedFileRechecksTrustBeforeRelease(t *testing.T) {
	for _, moment := range []string{"before signing", "during signing"} {
		t.Run(moment, func(t *testing.T) {
			forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
				id := uuid.NewString()
				store := trustedDocuments(g, id)
				signer := &changingSigner{&expiringSignerSpy{}, func() {}}
				if moment == "before signing" {
					store.beforeSign = func() { change.apply(g) }
				} else {
					signer.change = func() { change.apply(g) }
				}
				rec := g.serve(FileHandler(store, signer, WithScopedFile(), WithFileAudit(g.audit)),
					scopedRequest(t, http.MethodGet, "/documents/"+id+"/file", id))
				change.requireAnswer(t, rec, "signed.example")
				change.requireRefusal(t, g, "file_sign")
			})
		})
	}
}

// transactionStore reports whether the store callback of a file request runs.
type transactionStore struct {
	*scopedMockStore
	open bool
}

func (s *transactionStore) WithScopedDocumentFile(ctx context.Context, principal domain.Principal, id domain.DocumentID, sign func(context.Context, string) error) (domain.ScopedFileResult, error) {
	s.open = true
	defer func() { s.open = false }()
	return s.scopedMockStore.WithScopedDocumentFile(ctx, principal, id, sign)
}

func TestScopedFileChecksTrustOutsideTheTransaction(t *testing.T) {
	id := uuid.NewString()
	principal := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	store := &transactionStore{scopedMockStore: trustedDocuments(&trustGate{principal: principal}, id)}
	checks := 0
	subject := middleware.VerifiedSubject{Principal: principal, ExpiresAt: time.Now().Add(time.Minute), RecheckTrust: func() error {
		checks++
		require.False(t, store.open, "the check can wait and must not hold the transaction")
		return nil
	}}
	r := scopedRequest(t, http.MethodGet, "/documents/"+id+"/file", id)
	rec := httptest.NewRecorder()
	FileHandler(store, &expiringSignerSpy{}, WithScopedFile())(rec, r.WithContext(middleware.ContextWithSubject(r.Context(), subject)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, checks)
}

func TestScopedDeletionRechecksTrustBeforeTheIntent(t *testing.T) {
	forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
		id := uuid.NewString()
		store := trustedDocuments(g, id)
		storage := &deleteStorageSpy{}
		begun := false
		store.beforeBegin = func() { begun = true }
		remove := DeleteHandler(store, storage, storage, WithScopedDeletion(), WithDeleteAudit(g.audit), withCleanupTargetsForTest("originals", "index"))
		r := scopedRequest(t, http.MethodDelete, "/documents/"+id, id)
		r.Header.Set(incarnationHeaderName, store.docs[id].summary.Incarnation)
		rec := g.serve(func(w http.ResponseWriter, r *http.Request) {
			change.apply(g)
			remove(w, r)
		}, r)
		if change.status == 0 {
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.NotContains(t, store.docs, id)
		} else {
			require.Equal(t, change.status, rec.Code)
			require.JSONEq(t, change.body, rec.Body.String())
			require.False(t, begun)
			require.Contains(t, store.docs, id)
			require.Empty(t, storage.objects)
			require.Empty(t, storage.vectors)
		}
		change.requireRefusal(t, g, "document_delete")
	})
}

// changingBody applies a trust change while the body is being read.
type changingBody struct {
	io.Reader
	change func()
}

func (b *changingBody) Read(p []byte) (int, error) {
	if b.change != nil {
		b.change()
		b.change = nil
	}
	return b.Reader.Read(p)
}

func (b *changingBody) Close() error { return nil }

func TestOwnedIngestRechecksTrustAfterTheBody(t *testing.T) {
	for _, upload := range []struct {
		name    string
		request func(*testing.T) *http.Request
	}{
		{"json", func(t *testing.T) *http.Request { return ownedJSON(t, `{"content":"`+ownedBody+`"}`) }},
		{"multipart", func(t *testing.T) *http.Request { return ownedUpload(t, false, []byte(ownedBody)) }},
	} {
		t.Run(upload.name, func(t *testing.T) {
			forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
				h := newOwnedHarness(t, WithIngestAudit(g.audit))
				r := upload.request(t)
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				r.Body = &changingBody{Reader: bytes.NewReader(body), change: func() { change.apply(g) }}
				rec := g.serve(h.handler, r)
				if change.status == 0 {
					require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
					require.Len(t, h.store.accepted, 1)
				} else {
					require.Equal(t, change.status, rec.Code, rec.Body.String())
					require.JSONEq(t, change.body, rec.Body.String())
					require.Empty(t, h.store.accepted)
					require.Empty(t, h.objects.uploads)
				}
				change.requireRefusal(t, g, "ingest")
			})
		})
	}
}

// changingObjects applies a trust change while the source file is written.
type changingObjects struct {
	*ownedObjects
	change func()
}

func (o *changingObjects) Upload(ctx context.Context, id, docType, name string, ft extractor.FileType, r io.Reader) (string, error) {
	o.change()
	return o.ownedObjects.Upload(ctx, id, docType, name, ft, r)
}

func TestOwnedUploadRechecksTrustBeforeAcceptance(t *testing.T) {
	forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
		h := newOwnedHarness(t)
		objects := &changingObjects{h.objects, func() { change.apply(g) }}
		upload := IngestHandler(nil, h.store, objects, 1<<20,
			WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff), textExtractor(h), WithIngestAudit(g.audit))
		rec := g.serve(upload, ownedUpload(t, false, []byte(ownedBody)))
		require.Len(t, h.objects.uploads, 1)
		if change.status == 0 {
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			require.Len(t, h.store.accepted, 1)
			require.Empty(t, h.objects.deleted)
		} else {
			require.Equal(t, change.status, rec.Code, rec.Body.String())
			require.JSONEq(t, change.body, rec.Body.String())
			require.Empty(t, h.store.accepted)
			require.Equal(t, h.objects.uploads, h.objects.deleted, "the unaccepted file is removed")
		}
		change.requireRefusal(t, g, "ingest")
	})
}

func TestOwnedRetryRechecksTrustBeforeEachAcceptance(t *testing.T) {
	pdf := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	for _, step := range []struct {
		name     string
		accepted int
	}{{"first", 0}, {"second", 1}} {
		t.Run(step.name, func(t *testing.T) {
			forEachTrustChange(t, func(t *testing.T, change trustChange, g *trustGate) {
				id := uuid.NewString()
				h := newOwnedHarness(t)
				h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
				h.store.results = []domain.AcceptOutcome{domain.AcceptNeedsPDFText, domain.AcceptRequeued}
				h.rebuild(1<<20, WithIngestAudit(g.audit),
					WithMixedPDFOCR(func(ctx context.Context, data []byte) (domain.PDFPages, error) {
						if step.accepted == 0 {
							change.apply(g)
						}
						return inspectOwnedTestPDF(ctx, data)
					}),
					WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) {
						if step.accepted == 1 {
							change.apply(g)
						}
						return "Historical parser text", nil
					}))
				rec := g.serve(h.handler, ownedUploadFile(t, false, "register.pdf", pdf, uploadPart{"document_id", id}))
				if change.status == 0 {
					require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
					require.Len(t, h.store.accepted, 2)
				} else {
					require.Equal(t, change.status, rec.Code, rec.Body.String())
					require.JSONEq(t, change.body, rec.Body.String())
					require.Len(t, h.store.accepted, step.accepted)
				}
				change.requireRefusal(t, g, "ingest")
			})
		})
	}
}

func TestTrustCheckAfterTheDeadlineIsAnExpiredCredential(t *testing.T) {
	expires := time.Now()
	subject := middleware.VerifiedSubject{ExpiresAt: expires, RecheckTrust: func() error { return subjectauth.ErrAuthorityUnavailable }}
	refusal := checkTrust(subject, func() time.Time { return expires })
	require.NotNil(t, refusal)
	require.Equal(t, http.StatusUnauthorized, refusal.status)
	require.Equal(t, "credential_expired", refusal.reason)
	refusal = checkTrust(subject, func() time.Time { return expires.Add(-time.Second) })
	require.NotNil(t, refusal)
	require.Equal(t, http.StatusServiceUnavailable, refusal.status)

	subject.RecheckTrust = func() error { return nil }
	refusal = checkTrust(subject, func() time.Time { return expires })
	require.NotNil(t, refusal, "a wait that succeeds can still pass the expiry")
	require.Equal(t, "credential_expired", refusal.reason)
}
