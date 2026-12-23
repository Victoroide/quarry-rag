package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// ownedStore records every call so a test can prove which ones never happened.
type ownedStore struct {
	domain.ChunkStore
	targets      map[string]domain.OwnedTarget
	forbidden    bool
	authorized   []string
	accepted     []domain.AcceptRequest
	result       domain.AcceptOutcome
	results      []domain.AcceptOutcome
	onAccept     func(int)
	acceptErr    error
	storedKey    *string
	sharedReads  int
	keyLookupErr error
	onKeyLookup  func()
}

func (s *ownedStore) AuthorizeOwnedIngest(_ context.Context, _ domain.Principal, _ string, supplied domain.DocumentID) (domain.OwnedTarget, error) {
	s.authorized = append(s.authorized, string(supplied))
	if s.forbidden {
		return domain.OwnedTarget{Decision: domain.OwnedForbidden}, nil
	}
	if supplied == "" {
		return domain.OwnedTarget{Decision: domain.OwnedNew}, nil
	}
	if target, ok := s.targets[string(supplied)]; ok {
		return target, nil
	}
	return domain.OwnedTarget{Decision: domain.OwnedNotFound}, nil
}

func (s *ownedStore) AcceptDocument(_ context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	s.accepted = append(s.accepted, req)
	outcome := s.result
	if len(s.results) > 0 {
		outcome, s.results = s.results[0], s.results[1:]
	}
	if s.onAccept != nil {
		s.onAccept(len(s.accepted))
	}
	return domain.AcceptResult{DocumentID: req.Document.ID, Outcome: outcome, Incarnation: req.Owner.Incarnation}, s.acceptErr
}

func (s *ownedStore) CheckFingerprint(context.Context, string) (domain.DocumentID, bool, error) {
	s.sharedReads++
	return "", false, nil
}

func (s *ownedStore) GetDocument(context.Context, domain.DocumentID) (*domain.Document, error) {
	s.sharedReads++
	return nil, nil
}

func (s *ownedStore) GetDocumentS3Key(context.Context, domain.DocumentID) (*string, error) {
	if s.onKeyLookup != nil {
		s.onKeyLookup()
	}
	return s.storedKey, s.keyLookupErr
}

type ownedObjects struct {
	uploads   []string
	deleted   []string
	uploadErr error
}

func (o *ownedObjects) Upload(_ context.Context, id, _, _ string, _ extractor.FileType, r io.Reader) (string, error) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return "", err
	}
	key := "object/" + id
	o.uploads = append(o.uploads, key)
	return key, o.uploadErr
}

func (o *ownedObjects) Delete(_ context.Context, key string) error {
	o.deleted = append(o.deleted, key)
	return nil
}

type ownedHarness struct {
	store     *ownedStore
	objects   *ownedObjects
	extracted int
	handler   http.HandlerFunc
	principal domain.Principal
}

func newOwnedHarness(t *testing.T, opts ...IngestOption) *ownedHarness {
	t.Helper()
	h := &ownedHarness{
		store:     &ownedStore{result: domain.AcceptAccepted, targets: map[string]domain.OwnedTarget{}},
		objects:   &ownedObjects{},
		principal: domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()},
	}
	h.rebuild(1<<20, opts...)
	return h
}

// rebuild installs a handler whose extractor reads the upload as text.
func (h *ownedHarness) rebuild(maxUpload int64, extra ...IngestOption) {
	opts := append([]IngestOption{WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff), textExtractor(h)}, extra...)
	h.handler = IngestHandler(nil, h.store, h.objects, maxUpload, opts...)
}

func (h *ownedHarness) serve(r *http.Request) *httptest.ResponseRecorder {
	return h.serveAs(r, h.principal, time.Now().Add(time.Minute))
}

func (h *ownedHarness) serveAs(r *http.Request, principal domain.Principal, expires time.Time) *httptest.ResponseRecorder {
	r = r.WithContext(middleware.ContextWithSubject(r.Context(), middleware.VerifiedSubject{Principal: principal, ExpiresAt: expires}))
	rec := httptest.NewRecorder()
	h.handler(rec, r)
	return rec
}

const ownedBody = "a longer synthetic document body"

type uploadPart struct{ name, value string }

// ownedUpload builds a multipart body whose fields and file appear in the given order.
func ownedUpload(t *testing.T, fileFirst bool, data []byte, fields ...uploadPart) *http.Request {
	t.Helper()
	return ownedUploadFile(t, fileFirst, "notes.txt", data, fields...)
}

func ownedUploadFile(t *testing.T, fileFirst bool, filename string, data []byte, fields ...uploadPart) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	writeFile := func() {
		part, err := mw.CreateFormFile("file", filename)
		require.NoError(t, err)
		_, err = part.Write(data)
		require.NoError(t, err)
	}
	if fileFirst {
		writeFile()
	}
	for _, field := range fields {
		require.NoError(t, mw.WriteField(field.name, field.value))
	}
	if !fileFirst {
		writeFile()
	}
	require.NoError(t, mw.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func ownedJSON(t *testing.T, body string) *http.Request {
	t.Helper()
	return validationJSONRequest(t, "/ingest", body)
}

func textExtractor(h *ownedHarness) IngestOption {
	return WithExtractor(func(_ context.Context, _ extractor.FileType, data []byte) (string, error) {
		h.extracted++
		return string(data), nil
	})
}

func TestOwnedIngestRefusesWithoutVerifiedSubject(t *testing.T) {
	h := newOwnedHarness(t)
	rec := httptest.NewRecorder()
	h.handler(rec, ownedJSON(t, `{"content":"private"}`))
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = h.serveAs(ownedJSON(t, `{"content":"private"}`), h.principal, time.Now().Add(-time.Second))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "an expired credential never starts an acceptance")
	require.Empty(t, h.store.authorized)
	require.Empty(t, h.store.accepted)
}

func TestOwnedIngestRequiresPrivateIdentity(t *testing.T) {
	store := &ownedStore{result: domain.AcceptAccepted}
	for name, opts := range map[string][]IngestOption{
		"default collection identity": {WithOwnedIngestion()},
		"explicit collection":         {WithOwnedIngestion(), WithContentDedup(domain.ContentDedupCollection)},
	} {
		t.Run(name, func(t *testing.T) {
			handler := IngestHandler(nil, store, nil, 1<<20, opts...)
			r := ownedJSON(t, `{"content":"private"}`)
			r = r.WithContext(middleware.ContextWithSubject(r.Context(), middleware.VerifiedSubject{
				Principal: domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}, ExpiresAt: time.Now().Add(time.Minute)}))
			rec := httptest.NewRecorder()
			handler(rec, r)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		})
	}
	require.Empty(t, store.authorized)
	require.Empty(t, store.accepted)
}

func TestOwnedIngestRequiresOwnerAwareStore(t *testing.T) {
	handler := IngestHandler(nil, &validationAcceptStore{}, nil, 1<<20, WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff))
	r := ownedJSON(t, `{"content":"private"}`)
	r = r.WithContext(middleware.ContextWithSubject(r.Context(), middleware.VerifiedSubject{
		Principal: domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}, ExpiresAt: time.Now().Add(time.Minute)}))
	rec := httptest.NewRecorder()
	handler(rec, r)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestOwnedJSONIngestStampsTheVerifiedOwner(t *testing.T) {
	h := newOwnedHarness(t)
	rec := h.serve(ownedJSON(t, `{"content":"private text","collection":"team","doc_type":"note","metadata":{"topic":"a"}}`))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	require.Len(t, h.store.accepted, 1)
	req := h.store.accepted[0]
	require.Equal(t, h.principal, req.Owner.Principal)
	_, err := uuid.Parse(req.Owner.Incarnation)
	require.NoError(t, err)
	require.NotEqual(t, string(req.Document.ID), req.Owner.Incarnation)
	require.Equal(t, domain.ContentDedupOff, req.ContentDedup)
	require.True(t, req.SupportsScopedVectors)
	require.False(t, req.CallerSupplied)
	require.Equal(t, "team", req.Collection)
	require.Equal(t, chunker.ScopedFingerprint("team", "private text"), req.Fingerprint)
	require.Zero(t, h.store.sharedReads)
}

func TestOwnedJSONSuppliedIdentityDecisions(t *testing.T) {
	reserved, existing := uuid.NewString(), uuid.NewString()
	reservedIncarnation, existingIncarnation := uuid.NewString(), uuid.NewString()
	targets := map[string]domain.OwnedTarget{
		reserved: {Decision: domain.OwnedReserved, Incarnation: reservedIncarnation},
		existing: {Decision: domain.OwnedExisting, Incarnation: existingIncarnation},
	}
	for _, tc := range []struct {
		name, id, incarnation string
		outcome               domain.AcceptOutcome
		status                int
	}{
		{"reservation", reserved, reservedIncarnation, domain.AcceptAccepted, http.StatusAccepted},
		{"own retry", existing, existingIncarnation, domain.AcceptRequeued, http.StatusAccepted},
		{"own duplicate", existing, existingIncarnation, domain.AcceptDuplicate, http.StatusOK},
		{"own processing", existing, existingIncarnation, domain.AcceptInProgress, http.StatusAccepted},
		{"own conflict", existing, existingIncarnation, domain.AcceptConflict, http.StatusConflict},
		{"own retry at capacity", existing, existingIncarnation, domain.AcceptQueueFull, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOwnedHarness(t)
			h.store.targets, h.store.result = targets, tc.outcome
			rec := h.serve(ownedJSON(t, `{"content":"private","document_id":"`+strings.ToUpper(tc.id)+`"}`))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, []string{tc.id}, h.store.authorized, "authorization receives the canonical identity")
			require.Len(t, h.store.accepted, 1)
			require.Equal(t, tc.incarnation, h.store.accepted[0].Owner.Incarnation)
			require.True(t, h.store.accepted[0].CallerSupplied)
			require.Zero(t, h.store.sharedReads)
		})
	}
}

func TestOwnedUnusableIdentitiesAreIndistinguishable(t *testing.T) {
	// Missing, unreserved, deleted, unassigned and foreign identities are one decision.
	// The harness cannot tell them apart, so the handler must answer identically
	// and touch nothing: no shared lookup, no extraction, no object write, no acceptance.
	run := func(name string, request func(id string) *http.Request) {
		t.Run(name, func(t *testing.T) {
			var first *httptest.ResponseRecorder
			for range 3 {
				h := newOwnedHarness(t)
				h.rebuild(1 << 20)
				rec := h.serve(request(uuid.NewString()))
				require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
				require.Zero(t, h.store.sharedReads)
				require.Empty(t, h.store.accepted)
				require.Empty(t, h.objects.uploads)
				require.Zero(t, h.extracted)
				if first == nil {
					first = rec
					continue
				}
				require.Equal(t, first.Body.String(), rec.Body.String())
				require.Equal(t, first.Header(), rec.Header())
			}
		})
	}
	run("json", func(id string) *http.Request { return ownedJSON(t, `{"content":"private","document_id":"`+id+`"}`) })
	run("multipart", func(id string) *http.Request {
		return ownedUpload(t, true, []byte(ownedBody), uploadPart{"document_id", id})
	})
}

func TestOwnedForbiddenCollectionStopsBeforeAnyEffect(t *testing.T) {
	for _, fileFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("file first %v", fileFirst), func(t *testing.T) {
			h := newOwnedHarness(t)
			h.store.forbidden = true
			rec := h.serve(ownedUpload(t, fileFirst, []byte(ownedBody), uploadPart{"collection", "locked"}, uploadPart{"document_id", uuid.NewString()}))
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			require.Zero(t, h.extracted)
			require.Empty(t, h.objects.uploads)
			require.Empty(t, h.store.accepted)
			require.Zero(t, h.store.sharedReads)
		})
	}
}

func TestOwnedMultipartBehaviorIsIndependentOfFieldOrder(t *testing.T) {
	fields := []uploadPart{{"collection", "team"}, {"doc_type", "note"}, {"metadata", `{"a":1}`}}
	var accepted []domain.AcceptRequest
	for _, fileFirst := range []bool{true, false} {
		h := newOwnedHarness(t)
		h.rebuild(1 << 20)
		rec := h.serve(ownedUpload(t, fileFirst, []byte(ownedBody), fields...))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Len(t, h.store.accepted, 1)
		accepted = append(accepted, h.store.accepted[0])
	}
	require.Equal(t, accepted[0].Collection, accepted[1].Collection)
	require.Equal(t, accepted[0].DocType, accepted[1].DocType)
	require.Equal(t, accepted[0].Fingerprint, accepted[1].Fingerprint)
	require.Equal(t, accepted[0].Document.Metadata, accepted[1].Document.Metadata)

	for _, fileFirst := range []bool{true, false} {
		h := newOwnedHarness(t)
		h.rebuild(64)
		rec := h.serve(ownedUpload(t, fileFirst, bytes.Repeat([]byte("x"), 4096), fields...))
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, "the limit applies whatever the field order")
		require.Empty(t, h.store.authorized)
	}
}

func TestOwnedMultipartRejectsRepeatedFieldsAndQueryFields(t *testing.T) {
	id := uuid.NewString()
	for name, parts := range map[string][]uploadPart{
		"document":   {{"document_id", id}, {"document_id", id}},
		"collection": {{"collection", "a"}, {"collection", "b"}},
		"doc type":   {{"doc_type", "a"}, {"doc_type", "b"}},
		"metadata":   {{"metadata", `{}`}, {"metadata", `{}`}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOwnedHarness(t)
			rec := h.serve(ownedUpload(t, false, []byte(ownedBody), parts...))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Empty(t, h.store.authorized)
		})
	}
}

func TestOwnedMultipartRefusesFieldsNamedInTheQuery(t *testing.T) {
	id := uuid.NewString()
	for _, tc := range []struct{ query, message string }{
		{"document_id=" + id, "document_id must be sent as a form field"},
		{"document_id=", "document_id must be sent as a form field"},
		{"doc_type=note", "doc_type must be sent as a form field"},
		{"collection=elsewhere", "collection must be sent as a form field"},
		{"metadata=%7B%7D", "metadata must be sent as a form field"},
		{"collection", "collection must be sent as a form field"},
		{"doc%5Ftype=note", "doc_type must be sent as a form field"},
		{"trace=1&doc_type=note", "doc_type must be sent as a form field"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			h := newOwnedHarness(t)
			r := ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", id})
			r.URL.RawQuery = tc.query
			rec := h.serve(r)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.JSONEq(t, `{"error":"validation","message":"`+tc.message+`"}`, rec.Body.String())
			require.Empty(t, h.store.authorized, "the check runs before authorization")
			require.Empty(t, h.store.accepted)
			require.Empty(t, h.objects.uploads)
		})
	}
	h := newOwnedHarness(t)
	r := ownedUpload(t, false, []byte(ownedBody))
	r.URL.RawQuery = "trace=1&doc_type_hint=note"
	require.Equal(t, http.StatusAccepted, h.serve(r).Code)
	require.Equal(t, []string{""}, h.store.authorized, "an unrelated query parameter is ignored")
}

func TestOwnedMultipartRefusesAFieldNamedInTheQueryBeforeAdmission(t *testing.T) {
	limiter := extractor.NewLimiter(1, 0)
	release, err := limiter.Acquire(t.Context())
	require.NoError(t, err)
	defer release()
	h := newOwnedHarness(t, WithUploadLimiter(limiter))
	r := ownedUpload(t, false, []byte(ownedBody))
	r.URL.RawQuery = "doc_type=note"
	rec := h.serve(r)
	require.Equal(t, http.StatusBadRequest, rec.Code, "a refused request does not wait for an upload slot: %s", rec.Body.String())
	require.Empty(t, h.store.authorized)
}

func TestOwnedMultipartRefusesARepeatedFileAndAnUnparseableQuery(t *testing.T) {
	h := newOwnedHarness(t)
	var twoFiles bytes.Buffer
	mw := multipart.NewWriter(&twoFiles)
	for _, name := range []string{"first.txt", "second.txt"} {
		part, err := mw.CreateFormFile("file", name)
		require.NoError(t, err)
		_, err = part.Write([]byte(ownedBody))
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &twoFiles)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	rec := h.serve(r)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"validation","message":"file field must be supplied exactly once"}`, rec.Body.String())
	require.Empty(t, h.store.authorized)

	r = ownedUpload(t, false, []byte(ownedBody))
	r.URL.RawQuery = "a=1;b=2"
	rec = h.serve(r)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"validation","message":"invalid query parameters"}`, rec.Body.String())
	require.Empty(t, h.store.authorized)
}

func TestOwnedIngestRejectsReservedMetadata(t *testing.T) {
	for _, key := range []string{
		"tenant_id", "Tenant_ID", "document_revision", "Document_Revision",
		"vector_attempt", "Vector_Attempt", "document_incarnation", "Document_Incarnation",
		"owner_id", "principal_id", "incarnation", "doc_id", "document_id",
		"collection", "doc_type", "chunk_index", "kind", "text",
		"pages", "Pages", "table_ids", "row_ids",
	} {
		t.Run(key, func(t *testing.T) {
			h := newOwnedHarness(t)
			rec := h.serve(ownedJSON(t, `{"content":"private","metadata":{"`+key+`":"x"}}`))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			rec = h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"metadata", `{"` + key + `":"x"}`}))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Empty(t, h.store.authorized)
			require.Empty(t, h.store.accepted)
		})
	}
	h := newOwnedHarness(t)
	require.Equal(t, http.StatusAccepted, h.serve(ownedJSON(t, `{"content":"private","metadata":{"topic":"a","nested":{"tenant_id":"b"}}}`)).Code)
}

func TestOwnedUploadObjectIsPinnedToTheIntendedIncarnation(t *testing.T) {
	reserved, reservedIncarnation := uuid.NewString(), uuid.NewString()
	h := newOwnedHarness(t)
	h.rebuild(1 << 20)
	h.store.targets[reserved] = domain.OwnedTarget{Decision: domain.OwnedReserved, Incarnation: reservedIncarnation}
	require.Equal(t, http.StatusAccepted, h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", reserved})).Code)
	require.Len(t, h.objects.uploads, 1)
	require.True(t, strings.HasPrefix(h.objects.uploads[0], "object/"+reserved+"/"+reservedIncarnation+"/"), h.objects.uploads[0])
	require.Equal(t, reservedIncarnation, h.store.accepted[0].Owner.Incarnation)

	require.Equal(t, http.StatusAccepted, h.serve(ownedUpload(t, false, []byte(ownedBody))).Code)
	require.Len(t, h.objects.uploads, 2)
	created := h.store.accepted[1]
	require.True(t, strings.HasPrefix(h.objects.uploads[1], "object/"+string(created.Document.ID)+"/"+created.Owner.Incarnation+"/"), h.objects.uploads[1])
	require.NotEqual(t, h.objects.uploads[0], h.objects.uploads[1])
}

func TestOwnedExistingRetryWritesNoObject(t *testing.T) {
	existing, incarnation := uuid.NewString(), uuid.NewString()
	for _, tc := range []struct {
		outcome domain.AcceptOutcome
		status  int
	}{{domain.AcceptQueueFull, http.StatusServiceUnavailable}, {domain.AcceptConflict, http.StatusConflict}, {domain.AcceptRequeued, http.StatusAccepted}} {
		h := newOwnedHarness(t)
		h.rebuild(1 << 20)
		h.store.targets[existing] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: incarnation}
		h.store.result = tc.outcome
		rec := h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", existing}))
		require.Equal(t, tc.status, rec.Code, rec.Body.String())
		require.Empty(t, h.objects.uploads)
		require.Empty(t, h.objects.deleted)
		require.Len(t, h.store.accepted, 1)
	}
}

func TestOwnedJournalIsOffByDefaultAndStillRemovesRefusedAttempts(t *testing.T) {
	other := "object/replacement"
	for _, tc := range []struct {
		name    string
		outcome domain.AcceptOutcome
		err     error
		stored  *string
		status  int
	}{
		{"permission revoked", domain.AcceptForbidden, nil, nil, http.StatusForbidden},
		{"identity retired", domain.AcceptNotFound, nil, nil, http.StatusNotFound},
		{"queue full", domain.AcceptQueueFull, nil, nil, http.StatusServiceUnavailable},
		{"uncertain with a replacement's key", domain.AcceptConflict, errors.New("connection lost"), &other, http.StatusServiceUnavailable},
		{"uncertain without a stored key", domain.AcceptConflict, errors.New("connection lost"), nil, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOwnedHarness(t)
			h.rebuild(1 << 20)
			h.store.result, h.store.acceptErr, h.store.storedKey = tc.outcome, tc.err, tc.stored
			rec := h.serve(ownedUpload(t, false, []byte(ownedBody)))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Len(t, h.objects.uploads, 1)
			require.Equal(t, []string{h.objects.uploads[0]}, h.objects.deleted)
			require.NotContains(t, h.objects.deleted, other)
			require.Len(t, h.store.accepted, 1)
			require.Nil(t, h.store.accepted[0].SourceUpload)
		})
	}
	t.Run("uncertain acceptance that did commit keeps its object", func(t *testing.T) {
		h := newOwnedHarness(t)
		attempt := "object/attempt"
		h.store.storedKey = &attempt
		releaseAttemptObject(t.Context(), h.store, h.objects, "doc", attempt, errors.New("response lost"))
		require.Empty(t, h.objects.deleted, "the stored key equal to the attempt's key proves the commit")
		h.store.storedKey, h.store.keyLookupErr = nil, errors.New("unreadable")
		releaseAttemptObject(t.Context(), h.store, h.objects, "doc", attempt, errors.New("response lost"))
		require.Empty(t, h.objects.deleted, "an unreadable state keeps the object for reconciliation")
	})
	t.Run("failed upload accepts nothing", func(t *testing.T) {
		h := newOwnedHarness(t)
		h.rebuild(1 << 20)
		h.objects.uploadErr = errors.New("storage down")
		rec := h.serve(ownedUpload(t, false, []byte(ownedBody)))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Empty(t, h.store.accepted)
	})
}

func TestOwnedIdenticalBytesFromTwoPrincipalsStayIndependent(t *testing.T) {
	h := newOwnedHarness(t)
	h.rebuild(1 << 20)
	second := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	for _, principal := range []domain.Principal{h.principal, second} {
		rec := h.serveAs(ownedUpload(t, false, []byte(ownedBody)), principal, time.Now().Add(time.Minute))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	}
	require.Len(t, h.store.accepted, 2)
	a, b := h.store.accepted[0], h.store.accepted[1]
	require.NotEqual(t, a.Document.ID, b.Document.ID)
	require.NotEqual(t, a.Owner.Incarnation, b.Owner.Incarnation)
	require.NotEqual(t, a.Owner.Principal, b.Owner.Principal)
	require.NotEqual(t, *a.Document.S3Key, *b.Document.S3Key)
	require.Zero(t, h.store.sharedReads)
}

func TestOwnedDeferredOCRUsesPrivateIdentity(t *testing.T) {
	h := newOwnedHarness(t, WithOCR(true), WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) {
		return "", extractor.ErrNoText
	}))
	data := []byte("%PDF-1.4\nsynthetic image-only PDF")
	r := ocrUpload(t, "scan.pdf", "team", data)
	rec := h.serve(r)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, h.store.accepted, 1)
	req := h.store.accepted[0]
	require.Equal(t, "ocr_pending", req.Document.TextSource)
	require.Empty(t, req.Document.Content)
	require.True(t, req.RequireSource)
	require.Equal(t, domain.ContentDedupOff, req.ContentDedup)
	require.Equal(t, chunker.ScopedFingerprint("team", string(data)), req.Fingerprint)
	require.Len(t, h.objects.uploads, 1)
	require.Zero(t, h.store.sharedReads)
}

func TestOwnedMixedPDFNeverUsesSharedOrLegacyLookups(t *testing.T) {
	h := newOwnedHarness(t, WithMixedPDFOCR(func(ctx context.Context, data []byte) (domain.PDFPages, error) {
		return extractor.ExtractPDFPages(ctx, bytes.NewReader(data))
	}))
	data := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	rec := h.serve(ocrUpload(t, "register.pdf", "team", data))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, h.store.accepted, 1, "one authorized acceptance replaces every shared pre-lookup")
	req := h.store.accepted[0]
	require.NotNil(t, req.PDF)
	require.False(t, req.TryLegacyPDFText)
	require.Equal(t, domain.ContentDedupOff, req.ContentDedup)
	require.Equal(t, pdfProfileFingerprint(domain.MixedPDFProfile, "team", string(data)), req.Fingerprint)
	require.Zero(t, h.store.sharedReads)
	require.Len(t, h.objects.uploads, 1)
}

func TestOwnedDocumentContentFingerprintStaysPrivate(t *testing.T) {
	// Two principals uploading the same JSON text each get their own document.
	h := newOwnedHarness(t)
	for range 2 {
		require.Equal(t, http.StatusAccepted, h.serve(ownedJSON(t, `{"content":"same text"}`)).Code)
	}
	require.Len(t, h.store.accepted, 2)
	require.NotEqual(t, h.store.accepted[0].Document.ID, h.store.accepted[1].Document.ID)
	require.Zero(t, h.store.sharedReads)
}

func TestOwnedEvaluationReceiptsAreRefused(t *testing.T) {
	h := newOwnedHarness(t)
	r := ownedJSON(t, `{"content":"private"}`)
	r.Header.Set(evaluation.ReceiptHeader, "receipt")
	rec := h.serve(r)
	require.NotEqual(t, http.StatusAccepted, rec.Code)
	require.Empty(t, h.store.accepted)
}

func TestOwnedIngestMapsExpiredAcceptanceToUnauthorized(t *testing.T) {
	reserved, reservedIncarnation := uuid.NewString(), uuid.NewString()
	existing, existingIncarnation := uuid.NewString(), uuid.NewString()
	expires := time.Now().Add(time.Minute)

	for _, tc := range []struct {
		name          string
		request       func() *http.Request
		target        *domain.OwnedTarget
		suppliedID    string
		expectUpload  bool
		expectDeleted bool
	}{
		{
			name:    "json new",
			request: func() *http.Request { return ownedJSON(t, `{"content":"private"}`) },
		},
		{
			name:         "multipart new",
			request:      func() *http.Request { return ownedUpload(t, false, []byte(ownedBody)) },
			expectUpload: true, expectDeleted: true,
		},
		{
			name: "multipart reserved",
			request: func() *http.Request {
				return ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", reserved})
			},
			target:       &domain.OwnedTarget{Decision: domain.OwnedReserved, Incarnation: reservedIncarnation},
			suppliedID:   reserved,
			expectUpload: true, expectDeleted: true,
		},
		{
			name: "multipart retry",
			request: func() *http.Request {
				return ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", existing})
			},
			target:     &domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: existingIncarnation},
			suppliedID: existing,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOwnedHarness(t)
			h.rebuild(1 << 20)
			if tc.target != nil {
				h.store.targets[tc.suppliedID] = *tc.target
			}
			h.store.result = domain.AcceptUnauthorized
			rec := h.serveAs(tc.request(), h.principal, expires)
			require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			require.Len(t, h.store.accepted, 1)
			require.True(t, h.store.accepted[0].Owner.ValidUntil.Equal(expires))
			if tc.expectUpload {
				require.Len(t, h.objects.uploads, 1)
			} else {
				require.Empty(t, h.objects.uploads)
			}
			if tc.expectDeleted {
				require.Equal(t, h.objects.uploads, h.objects.deleted)
			} else {
				require.Empty(t, h.objects.deleted)
			}
		})
	}
}

func inspectOwnedTestPDF(ctx context.Context, data []byte) (domain.PDFPages, error) {
	return extractor.ExtractPDFPages(ctx, bytes.NewReader(data))
}

func TestOwnedHistoricalParserPDFRetry(t *testing.T) {
	pdf := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	const legacyText = "Historical\x00 parser text"
	for _, tc := range []struct {
		name       string
		second     domain.AcceptOutcome
		extractErr error
		status     int
		response   string
	}{
		{name: "requeued", second: domain.AcceptRequeued, status: http.StatusAccepted, response: "processing"},
		{name: "completed", second: domain.AcceptDuplicate, status: http.StatusOK, response: "already_ingested"},
		{name: "processing", second: domain.AcceptInProgress, status: http.StatusAccepted, response: "processing"},
		{name: "conflict", second: domain.AcceptConflict, status: http.StatusConflict, response: "conflict"},
		{name: "no_text", extractErr: extractor.ErrNoText, status: http.StatusConflict, response: "conflict"},
		{name: "extraction_timeout", extractErr: extractor.ErrExtractionTimeout, status: http.StatusUnprocessableEntity, response: "timeout"},
		{name: "extraction_unavailable", extractErr: extractor.ErrExtractionUnavailable, status: http.StatusServiceUnavailable, response: "unavailable"},
		{name: "canceled", extractErr: context.Canceled, status: http.StatusUnprocessableEntity, response: "unparseable"},
		{name: "revoked_during_extraction", second: domain.AcceptForbidden, status: http.StatusForbidden, response: "forbidden"},
		{name: "ownership_changed", second: domain.AcceptNotFound, status: http.StatusNotFound, response: "not_found"},
		{name: "expired", second: domain.AcceptUnauthorized, status: http.StatusUnauthorized, response: "unauthorized"},
		{name: "repeated_signal", second: domain.AcceptNeedsPDFText, status: http.StatusServiceUnavailable, response: "unavailable"},
		{name: "unexpected_source", second: domain.AcceptNeedsSource, status: http.StatusServiceUnavailable, response: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.NewString()
			r := ownedUploadFile(t, false, "register.pdf", pdf, uploadPart{"document_id", id}, uploadPart{"collection", "team"})
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			r = r.WithContext(ctx)
			body := &ownedCountedBody{ReadCloser: r.Body}
			r.Body = body

			h := newOwnedHarness(t)
			h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
			h.store.results = []domain.AcceptOutcome{domain.AcceptNeedsPDFText}
			var compatibilityCalls, readsAtAcceptance int
			h.store.onAccept = func(count int) {
				if count == 1 {
					readsAtAcceptance = body.reads
					if errors.Is(tc.extractErr, context.Canceled) {
						cancel()
					}
				}
			}
			h.rebuild(1<<20, WithMixedPDFOCR(inspectOwnedTestPDF), WithExtractor(func(ctx context.Context, kind extractor.FileType, data []byte) (string, error) {
				compatibilityCalls++
				require.Equal(t, extractor.FileTypePDF, kind)
				require.Equal(t, pdf, data)
				require.Len(t, h.store.accepted, 1, "acceptance must signal before compatibility extraction")
				require.Equal(t, readsAtAcceptance, body.reads)
				if errors.Is(tc.extractErr, context.Canceled) {
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				}
				h.store.result = tc.second
				return legacyText, tc.extractErr
			}))
			rec := h.serve(r)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"`+tc.response+`"`)
			require.Equal(t, 1, compatibilityCalls)
			require.Positive(t, readsAtAcceptance)
			require.Equal(t, readsAtAcceptance, body.reads)
			require.Empty(t, h.objects.uploads)
			require.Empty(t, h.objects.deleted)
			require.Zero(t, h.store.sharedReads)
			first := h.store.accepted[0]
			require.NotNil(t, first.PDF)
			require.Empty(t, first.LegacyParserFingerprint)
			require.False(t, first.TryLegacyPDFText)
			if tc.extractErr != nil {
				require.Len(t, h.store.accepted, 1)
				return
			}
			require.Len(t, h.store.accepted, 2)
			first.LegacyParserFingerprint = chunker.ScopedFingerprint("team", "Historical parser text")
			require.Equal(t, first, h.store.accepted[1])
		})
	}
}

type ownedCountedBody struct {
	io.ReadCloser
	reads int
}

func (b *ownedCountedBody) Read(p []byte) (int, error) {
	b.reads++
	return b.ReadCloser.Read(p)
}

func TestOwnedHistoricalParserPDFRetrySkipsCompatibilityExtraction(t *testing.T) {
	pdf := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	t.Run("new_and_reserved_skip", func(t *testing.T) {
		h := newOwnedHarness(t, WithMixedPDFOCR(inspectOwnedTestPDF))
		id := uuid.NewString()
		h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedReserved, Incarnation: uuid.NewString()}
		for _, fields := range [][]uploadPart{nil, {{"document_id", id}}} {
			rec := h.serve(ownedUploadFile(t, false, "register.pdf", pdf, fields...))
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		}
		require.Len(t, h.store.accepted, 2)
		require.Len(t, h.objects.uploads, 2)
		require.Zero(t, h.extracted)
		require.Zero(t, h.store.sharedReads)
	})
	t.Run("non_pdf_skip", func(t *testing.T) {
		h := newOwnedHarness(t, WithMixedPDFOCR(inspectOwnedTestPDF))
		id := uuid.NewString()
		h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
		h.store.result = domain.AcceptRequeued
		rec := h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", id}))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Len(t, h.store.accepted, 1)
		require.Equal(t, ownedBody, h.store.accepted[0].Document.Content)
		require.Nil(t, h.store.accepted[0].PDF)
		require.Zero(t, h.extracted)
		require.Empty(t, h.objects.uploads)
	})
	t.Run("parser_mode_unchanged", func(t *testing.T) {
		var calls int
		h := newOwnedHarness(t, WithExtractor(func(_ context.Context, ft extractor.FileType, data []byte) (string, error) {
			calls++
			require.Equal(t, extractor.FileTypePDF, ft)
			require.Equal(t, pdf, data)
			return ownedBody, nil
		}))
		id := uuid.NewString()
		h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
		h.store.result = domain.AcceptRequeued
		rec := h.serve(ownedUploadFile(t, false, "register.pdf", pdf, uploadPart{"document_id", id}))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Len(t, h.store.accepted, 1)
		require.Equal(t, chunker.ScopedFingerprint("", ownedBody), h.store.accepted[0].Fingerprint)
		require.Equal(t, 1, calls)
		require.Empty(t, h.objects.uploads)
	})
}

func TestOwnedUnresolvedOutcomeIsUnavailable(t *testing.T) {
	pdf := testutil.PDFWithPageAnnotation("", "BT /F1 14 Tf 20 150 Td (Operations register) Tj ET", "")
	for _, tc := range []struct {
		name     string
		existing bool
		json     bool
		outcome  domain.AcceptOutcome
	}{
		{name: "existing_source", existing: true, outcome: domain.AcceptNeedsSource},
		{name: "new_source", outcome: domain.AcceptNeedsSource},
		{name: "new_parser_text", outcome: domain.AcceptNeedsPDFText},
		{name: "json_parser_text", json: true, outcome: domain.AcceptNeedsPDFText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOwnedHarness(t, WithMixedPDFOCR(inspectOwnedTestPDF))
			h.store.result = tc.outcome
			var r *http.Request
			switch {
			case tc.existing:
				id := uuid.NewString()
				h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
				r = ownedUploadFile(t, false, "register.pdf", pdf, uploadPart{"document_id", id})
			case tc.json:
				r = ownedJSON(t, `{"content":"a longer synthetic document body"}`)
			default:
				r = ownedUploadFile(t, false, "register.pdf", pdf)
			}
			rec := h.serve(r)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"unavailable"`)
			require.Zero(t, h.extracted)
			require.Len(t, h.store.accepted, 1)
			if tc.existing || tc.json {
				require.Empty(t, h.objects.uploads)
			} else {
				require.Len(t, h.objects.uploads, 1)
			}
			require.Equal(t, h.objects.uploads, h.objects.deleted)
		})
	}
}

func newOwnedJournalHarness(t *testing.T) (*ownedHarness, *fakeJournal, *journaledObjects) {
	t.Helper()
	h := newOwnedHarness(t)
	trace := &journalTrace{}
	journal := &fakeJournal{trace: trace}
	objects := &journaledObjects{trace: trace, bucket: "owned-bucket", version: "version-1"}
	h.store.onAccept = func(int) { trace.add("accept") }
	h.store.onKeyLookup = func() { trace.add("lookup") }
	h.handler = IngestHandler(nil, h.store, objects, 1<<20,
		WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff), WithSourceUploadJournal(journal), textExtractor(h))
	return h, journal, objects
}

func TestOwnedJournalStagesBeforeWriteAndPinsIncarnation(t *testing.T) {
	h, journal, objects := newOwnedJournalHarness(t)
	reserved, incarnation := uuid.NewString(), uuid.NewString()
	h.store.targets[reserved] = domain.OwnedTarget{Decision: domain.OwnedReserved, Incarnation: incarnation}
	requests := [][]uploadPart{
		nil,
		{{"document_id", strings.ToUpper(reserved)}, {"collection", "team"}, {"doc_type", "note"}},
		{{"document_id", reserved}, {"collection", "team"}, {"doc_type", "note"}},
	}
	for i, fields := range requests {
		rec := h.serve(ownedUpload(t, false, []byte(ownedBody), fields...))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Len(t, journal.staged, i+1)
		require.Len(t, h.store.accepted, i+1)

		staged, accepted := journal.staged[i], h.store.accepted[i]
		docType := domain.DefaultDocType
		if i > 0 {
			docType = "note"
			require.Equal(t, reserved, string(accepted.Document.ID))
			require.Equal(t, incarnation, accepted.Owner.Incarnation)
		}
		require.Equal(t, accepted.Document.ID, staged.DocumentID)
		require.Equal(t, accepted.Collection, staged.Collection)
		require.Equal(t, objects.bucket, staged.Bucket)
		uploadID, err := uuid.Parse(staged.ID)
		require.NoError(t, err)
		require.Equal(t, uploadID.String(), staged.ID)
		wantKey := strings.Join([]string{"documents", docType, string(accepted.Document.ID), accepted.Owner.Incarnation, staged.ID, "notes.txt"}, "/")
		require.Equal(t, wantKey, staged.Key)
		require.Equal(t, []byte(ownedBody), objects.written[wantKey])
		require.Equal(t, &wantKey, accepted.Document.S3Key)
		require.Equal(t, &domain.SourceUploadLink{ID: staged.ID, VersionID: objects.version}, accepted.SourceUpload)
		require.Equal(t, objects.version, journal.acked[staged.ID])
	}
	require.Len(t, objects.written, len(requests), "retries get distinct per-attempt keys")
	require.Equal(t, []string{
		"stage", "begin", "put", "ack", "accept",
		"stage", "begin", "put", "ack", "accept",
		"stage", "begin", "put", "ack", "accept",
	}, journal.trace.names())
}

func TestOwnedExistingRetryWithJournalWritesNothing(t *testing.T) {
	h, journal, objects := newOwnedJournalHarness(t)
	id := uuid.NewString()
	h.store.targets[id] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
	h.store.result = domain.AcceptRequeued
	rec := h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", id}))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Empty(t, journal.staged)
	require.Empty(t, objects.written)
	require.Equal(t, []string{"accept"}, journal.trace.names())
	require.Nil(t, h.store.accepted[0].SourceUpload)
}

func TestOwnedJournalStopsBeforeWritingWhenAuthorizationRefuses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		forbidden bool
		status    int
	}{
		{"forbidden", true, http.StatusForbidden},
		{"missing", false, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, journal, objects := newOwnedJournalHarness(t)
			h.store.forbidden = tc.forbidden
			rec := h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"document_id", uuid.NewString()}))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Zero(t, h.extracted)
			require.Empty(t, journal.trace.names())
			require.Empty(t, journal.staged)
			require.Empty(t, objects.written)
			require.Empty(t, h.store.accepted)
		})
	}
}

func TestOwnedJournalRefusedAcceptanceLeavesUploadForReclamation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome domain.AcceptOutcome
		err     error
		status  int
	}{
		{"permission revoked", domain.AcceptForbidden, nil, http.StatusForbidden},
		{"identity retired", domain.AcceptNotFound, nil, http.StatusNotFound},
		{"credential expired", domain.AcceptUnauthorized, nil, http.StatusUnauthorized},
		{"upload reclaimed", domain.AcceptUploadExpired, nil, http.StatusServiceUnavailable},
		{"uncertain", domain.AcceptAccepted, errors.New("connection lost"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, journal, objects := newOwnedJournalHarness(t)
			h.store.result, h.store.acceptErr = tc.outcome, tc.err
			rec := h.serve(ownedUpload(t, false, []byte(ownedBody)))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, []string{"stage", "begin", "put", "ack", "accept"}, journal.trace.names())
			require.Len(t, journal.staged, 1)
			require.Contains(t, objects.written, journal.staged[0].Key)
			require.Len(t, h.store.accepted, 1)
			require.NotNil(t, h.store.accepted[0].SourceUpload)
		})
	}
}

func TestOwnedJournalFailsClosedWithoutSourceStoreSupport(t *testing.T) {
	t.Run("missing source store capability", func(t *testing.T) {
		h, journal, _ := newOwnedJournalHarness(t)
		h.rebuild(1<<20, WithSourceUploadJournal(journal))
		rec := h.serve(ownedUpload(t, false, []byte(ownedBody)))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Equal(t, "30", rec.Header().Get("Retry-After"))
		require.Contains(t, rec.Body.String(), "source file storage is unavailable")
		require.Empty(t, h.objects.uploads)
		require.Empty(t, h.store.accepted)
		require.Empty(t, journal.trace.names())
	})
	t.Run("journal unavailable", func(t *testing.T) {
		h, journal, objects := newOwnedJournalHarness(t)
		journal.stageErr = errors.New("journal unavailable")
		rec := h.serve(ownedUpload(t, false, []byte(ownedBody)))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Equal(t, "30", rec.Header().Get("Retry-After"))
		require.Equal(t, []string{"stage"}, journal.trace.names())
		require.Empty(t, objects.written)
		require.Empty(t, h.store.accepted)
	})
}
