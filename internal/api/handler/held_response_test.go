package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// heldWait is shorter than the 10 second limit of a removal, so a response that
// waits for the removal fails the call.
const heldWait = 5 * time.Second

// lockedBuffer lets a test read the log while server goroutines still write it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type deleteResult struct {
	key    string
	ctxErr error
	err    error
}

// gatedObjects is an object store whose delete blocks until the test lets it end.
type gatedObjects struct {
	mu       sync.Mutex
	uploads  []string
	deleted  []string
	puts     int
	failWith error

	started  chan string
	finished chan deleteResult
	release  chan struct{}
	once     sync.Once
}

func newGatedObjects() *gatedObjects {
	return &gatedObjects{started: make(chan string, 8), finished: make(chan deleteResult, 8), release: make(chan struct{})}
}

func (o *gatedObjects) letDeletesEnd() { o.once.Do(func() { close(o.release) }) }

func (o *gatedObjects) uploaded() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.uploads...)
}

func (o *gatedObjects) deletions() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.deleted...)
}

func (o *gatedObjects) Upload(_ context.Context, id, _, _ string, _ extractor.FileType, r io.Reader) (string, error) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return "", err
	}
	key := "object/" + id
	o.mu.Lock()
	o.uploads = append(o.uploads, key)
	o.mu.Unlock()
	return key, nil
}

func (o *gatedObjects) Delete(ctx context.Context, key string) error {
	o.mu.Lock()
	o.deleted = append(o.deleted, key)
	o.mu.Unlock()
	o.started <- key
	select {
	case <-o.release:
	case <-ctx.Done():
	}
	err := o.failWith
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	o.finished <- deleteResult{key: key, ctxErr: ctx.Err(), err: err}
	return err
}

func (*gatedObjects) Bucket() string { return "originals" }

func (*gatedObjects) NewKey(documentID, uploadID, docType, fileName string) string {
	return "documents/" + docType + "/" + documentID + "/" + uploadID + "/" + fileName
}

func (*gatedObjects) NewOwnedKey(documentID, incarnation, uploadID, docType, fileName string) string {
	return "documents/" + docType + "/" + documentID + "/" + incarnation + "/" + uploadID + "/" + fileName
}

func (o *gatedObjects) PutSource(_ context.Context, _ string, _ extractor.FileType, r io.Reader) (domain.SourceUploadResult, error) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return domain.SourceUploadResult{Settled: true}, err
	}
	o.mu.Lock()
	o.puts++
	o.mu.Unlock()
	return domain.SourceUploadResult{VersionID: "v1", Acknowledged: true, Settled: true}, nil
}

func (o *gatedObjects) writes() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.puts + len(o.uploads)
}

// gatedStore answers every acceptance with one outcome and can hold the
// acceptance or the lookup of the stored key until the test lets it go.
type gatedStore struct {
	domain.ChunkStore
	outcome   domain.AcceptOutcome
	acceptErr error

	mu         sync.Mutex
	accepted   []domain.AcceptRequest
	lookups    int
	storedAs   string // "", "attempt" or "other"
	lookupErr  error
	acceptHold chan struct{}
	acceptSeen chan struct{}
	lookupHold chan struct{}
	lookupSeen chan struct{}
}

func (s *gatedStore) AuthorizeOwnedIngest(context.Context, domain.Principal, string, domain.DocumentID) (domain.OwnedTarget, error) {
	return domain.OwnedTarget{Decision: domain.OwnedNew}, nil
}

func (s *gatedStore) AcceptDocument(_ context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	s.mu.Lock()
	s.accepted = append(s.accepted, req)
	hold, seen := s.acceptHold, s.acceptSeen
	s.mu.Unlock()
	if seen != nil {
		seen <- struct{}{}
		<-hold
	}
	return domain.AcceptResult{DocumentID: req.Document.ID, Outcome: s.outcome, Incarnation: ownerIncarnation(req)}, s.acceptErr
}

func ownerIncarnation(req domain.AcceptRequest) string {
	if req.Owner == nil {
		return ""
	}
	return req.Owner.Incarnation
}

func (s *gatedStore) CheckFingerprint(context.Context, string) (domain.DocumentID, bool, error) {
	return "", false, nil
}

func (s *gatedStore) GetDocumentS3Key(context.Context, domain.DocumentID) (*string, error) {
	s.mu.Lock()
	s.lookups++
	hold, seen := s.lookupHold, s.lookupSeen
	var attempt *string
	if len(s.accepted) > 0 {
		attempt = s.accepted[0].Document.S3Key
	}
	s.mu.Unlock()
	if seen != nil {
		seen <- struct{}{}
		<-hold
	}
	switch s.storedAs {
	case "attempt":
		return attempt, s.lookupErr
	case "other":
		other := "object/replacement"
		return &other, s.lookupErr
	}
	return nil, s.lookupErr
}

func (s *gatedStore) acceptedRequests() []domain.AcceptRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.AcceptRequest(nil), s.accepted...)
}

func (s *gatedStore) lookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups
}

type uploadVariant struct {
	name  string
	owned bool
}

var uploadVariants = []uploadVariant{{"service token", false}, {"owned", true}}

type uploadRig struct {
	variant  uploadVariant
	server   *httptest.Server
	store    *gatedStore
	objects  *gatedObjects
	journal  *fakeJournal
	logs     *lockedBuffer
	served   sync.WaitGroup
	requests chan context.Context
}

type rigConfig struct {
	variant      uploadVariant
	outcome      domain.AcceptOutcome
	acceptErr    error
	journal      bool
	writeTimeout time.Duration
}

func newUploadRig(t *testing.T, cfg rigConfig) *uploadRig {
	t.Helper()
	rig := &uploadRig{
		variant:  cfg.variant,
		store:    &gatedStore{outcome: cfg.outcome, acceptErr: cfg.acceptErr},
		objects:  newGatedObjects(),
		logs:     &lockedBuffer{},
		requests: make(chan context.Context, 8),
	}
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(rig.logs, nil)))
	var opts []IngestOption
	if cfg.variant.owned {
		opts = append(opts, WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff))
	}
	if cfg.journal {
		rig.journal = &fakeJournal{trace: &journalTrace{}}
		opts = append(opts, WithSourceUploadJournal(rig.journal))
	}
	ingest := IngestHandler(nil, rig.store, rig.objects, 1<<20, opts...)
	subject := middleware.VerifiedSubject{Principal: domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}, ExpiresAt: time.Now().Add(time.Hour)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ingest", func(w http.ResponseWriter, r *http.Request) {
		rig.served.Add(1)
		defer rig.served.Done()
		rig.requests <- r.Context()
		ingest(w, r.WithContext(middleware.ContextWithSubject(r.Context(), subject)))
	})
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	rig.server = httptest.NewUnstartedServer(middleware.ResponseDeadline(mux))
	if cfg.writeTimeout > 0 {
		rig.server.Config.WriteTimeout = cfg.writeTimeout
	}
	rig.server.Start()
	t.Cleanup(rig.server.Close)
	// Runs before the server closes, so no handler is left waiting on a delete.
	t.Cleanup(rig.objects.letDeletesEnd)
	return rig
}

func multipartUpload(t *testing.T) (string, *bytes.Buffer) {
	t.Helper()
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	part, err := mw.CreateFormFile("file", "notes.txt")
	require.NoError(t, err)
	_, err = part.Write(bytes.Repeat([]byte("plain text of a report "), 20))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return mw.FormDataContentType(), body
}

func (u *uploadRig) upload(ctx context.Context, t *testing.T) (*http.Response, error) {
	t.Helper()
	contentType, body := multipartUpload(t)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.server.URL+"/ingest", body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", contentType)
	return u.server.Client().Do(req)
}

// heldAnswer is a response whose body the test has already read.
type heldAnswer struct {
	StatusCode    int
	Header        http.Header
	Close         bool
	ContentLength int64
}

// answer posts an upload and reads the whole response. A server that finishes
// its answer only after the delete has ended fails the deadline, since the
// delete stays blocked for the whole call.
func (u *uploadRig) answer(t *testing.T) (got heldAnswer, body []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), heldWait)
	defer cancel()
	resp, err := u.upload(ctx, t)
	require.NoError(t, err, "the client must get the response while the removal is still blocked")
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return heldAnswer{StatusCode: resp.StatusCode, Header: resp.Header, Close: resp.Close, ContentLength: resp.ContentLength}, body
}

// ping makes a second request and reports whether it reused a connection.
func (u *uploadRig) ping(t *testing.T) (reused bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), heldWait)
	defer cancel()
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, u.server.URL+"/ping", http.NoBody)
	require.NoError(t, err)
	resp, err := u.server.Client().Do(req)
	require.NoError(t, err, "the next request must not wait for the removal")
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return reused
}

func apiErrorBody(kind, message string) string {
	return fmt.Sprintf(`{"error":%q,"message":%q}`+"\n", kind, message)
}

type refusedOutcome struct {
	name       string
	outcome    domain.AcceptOutcome
	status     int
	retryAfter string
	body       func(documentID string) string
	ownedOnly  bool
}

func accepted(state string) func(string) string {
	return func(id string) string { return fmt.Sprintf(`{"document_id":%q,"status":%q}`+"\n", id, state) }
}

func fixed(body string) func(string) string { return func(string) string { return body } }

var refusedOutcomes = []refusedOutcome{
	{name: "duplicate", outcome: domain.AcceptDuplicate, status: http.StatusOK, body: accepted("already_ingested")},
	{name: "in progress", outcome: domain.AcceptInProgress, status: http.StatusAccepted, body: accepted("processing")},
	{name: "requeued", outcome: domain.AcceptRequeued, status: http.StatusAccepted, body: accepted("processing")},
	{name: "conflict", outcome: domain.AcceptConflict, status: http.StatusConflict, body: fixed(apiErrorBody("conflict", "document_id already exists with different content"))},
	{name: "deletion conflict", outcome: domain.AcceptDeletionConflict, status: http.StatusConflict, body: fixed(apiErrorBody("conflict", "document_id is reserved by a deletion"))},
	{name: "mixed pdf retry", outcome: domain.AcceptOCRRetryRequired, status: http.StatusConflict, body: fixed(apiErrorBody("conflict", "retry the mixed PDF with its document_id"))},
	{name: "mixed pdf retry after expiry", outcome: domain.AcceptOCRRetryAfterExpiry, status: http.StatusConflict, body: fixed(apiErrorBody("conflict", "the mixed PDF result can be retried after it expires"))},
	{name: "not found", outcome: domain.AcceptNotFound, status: http.StatusNotFound, body: fixed(apiErrorBody("not_found", "document not found"))},
	{name: "forbidden", outcome: domain.AcceptForbidden, status: http.StatusForbidden, body: fixed(apiErrorBody("forbidden", "access denied"))},
	{name: "unauthorized", outcome: domain.AcceptUnauthorized, status: http.StatusUnauthorized, body: fixed(apiErrorBody("unauthorized", "invalid or missing credentials"))},
	{name: "queue full", outcome: domain.AcceptQueueFull, status: http.StatusServiceUnavailable, retryAfter: "30", body: fixed(apiErrorBody("queue", "ingest queue is full"))},
	{name: "frozen", outcome: domain.AcceptFrozen, status: http.StatusServiceUnavailable, retryAfter: "30", body: fixed(apiErrorBody("frozen", "document writes are paused for a vector migration"))},
	{name: "upload expired", outcome: domain.AcceptUploadExpired, status: http.StatusServiceUnavailable, retryAfter: "30", body: fixed(apiErrorBody("storage", "source file upload expired before acceptance; retry the upload"))},
	{name: "unknown outcome", outcome: domain.AcceptOutcome(99), status: http.StatusServiceUnavailable, body: fixed(apiErrorBody("unavailable", "document store unavailable"))},
	{name: "needs source", outcome: domain.AcceptNeedsSource, status: http.StatusServiceUnavailable, body: fixed(apiErrorBody("unavailable", "document store unavailable")), ownedOnly: true},
	{name: "needs pdf text", outcome: domain.AcceptNeedsPDFText, status: http.StatusServiceUnavailable, body: fixed(apiErrorBody("unavailable", "document store unavailable")), ownedOnly: true},
}

func TestRefusedUploadAnswersBeforeRemoval(t *testing.T) {
	for _, variant := range uploadVariants {
		for _, tc := range refusedOutcomes {
			if tc.ownedOnly && !variant.owned {
				continue
			}
			t.Run(variant.name+"/"+tc.name, func(t *testing.T) {
				rig := newUploadRig(t, rigConfig{variant: variant, outcome: tc.outcome})
				resp, body := rig.answer(t)

				require.Equal(t, tc.status, resp.StatusCode)
				require.Equal(t, tc.retryAfter, resp.Header.Get("Retry-After"))
				require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
				require.Equal(t, strconv.Itoa(len(body)), resp.Header.Get("Content-Length"))
				require.Equal(t, int64(len(body)), resp.ContentLength)
				require.True(t, resp.Close, "the response must close the connection")
				if variant.owned {
					require.Equal(t, "private, no-store", resp.Header.Get("Cache-Control"))
				}
				accepts := rig.store.acceptedRequests()
				require.Len(t, accepts, 1)
				require.Equal(t, tc.body(string(accepts[0].Document.ID)), string(body))

				require.False(t, rig.ping(t), "the next request opens a new connection")

				// The answer was complete while no delete had ended.
				key := awaitSignal(t, rig.objects.started, "the removal to start")
				require.Empty(t, rig.objects.finished)
				rig.objects.letDeletesEnd()
				done := awaitSignal(t, rig.objects.finished, "the removal to end")
				require.NoError(t, done.err)
				require.Equal(t, key, done.key)
				rig.served.Wait()
				require.Equal(t, rig.objects.uploaded(), rig.objects.deletions(), "one delete, for the key of this attempt")
				require.Len(t, rig.objects.uploaded(), 1)
				require.Equal(t, accepts[0].Document.S3Key, &key)
			})
		}
	}
}

// Without a response written by acceptance, the connection ends the way it
// did before: an empty 200 once the handler returns.
func TestRefusedUploadWithoutAResponseStillRemovesItsObject(t *testing.T) {
	for _, outcome := range []domain.AcceptOutcome{domain.AcceptNeedsSource, domain.AcceptNeedsPDFText} {
		rig := newUploadRig(t, rigConfig{variant: uploadVariants[0], outcome: outcome})
		rig.objects.letDeletesEnd()
		resp, body := rig.answer(t)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Empty(t, body)
		require.False(t, resp.Close)
		rig.served.Wait()
		require.Equal(t, rig.objects.uploaded(), rig.objects.deletions())
	}
}

func TestRefusedUploadRemovalStillRuns(t *testing.T) {
	for _, variant := range uploadVariants {
		t.Run(variant.name+"/client leaves before the response", func(t *testing.T) {
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptQueueFull})
			rig.store.acceptHold, rig.store.acceptSeen = make(chan struct{}), make(chan struct{}, 1)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failed := make(chan error, 1)
			go func() {
				resp, err := rig.upload(ctx, t)
				if err == nil {
					_ = resp.Body.Close()
				}
				failed <- err
			}()
			awaitSignal(t, rig.store.acceptSeen, "acceptance to start")
			requestCtx := awaitSignal(t, rig.requests, "the request context")
			cancel()
			require.Error(t, awaitSignal(t, failed, "the client to give up"))
			awaitSignal(t, requestCtx.Done(), "the server to see the client leave")
			rig.store.acceptHold <- struct{}{}

			key := awaitSignal(t, rig.objects.started, "the removal to start")
			rig.objects.letDeletesEnd()
			done := awaitSignal(t, rig.objects.finished, "the removal to end")
			require.NoError(t, done.ctxErr, "the removal does not end with the request")
			require.NoError(t, done.err)
			require.Equal(t, key, done.key)
			require.Equal(t, rig.objects.uploaded(), rig.objects.deletions())
		})

		t.Run(variant.name+"/write timeout shorter than the removal", func(t *testing.T) {
			const timeout = 150 * time.Millisecond
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptQueueFull, writeTimeout: timeout})
			resp, body := rig.answer(t)
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			require.JSONEq(t, `{"error":"queue","message":"ingest queue is full"}`, string(body))

			key := awaitSignal(t, rig.objects.started, "the removal to start")
			// The removal outlasts the write timeout, which only bounds the response.
			select {
			case <-rig.objects.finished:
				require.FailNow(t, "the removal ended before it was released")
			case <-time.After(3 * timeout):
			}
			rig.objects.letDeletesEnd()
			done := awaitSignal(t, rig.objects.finished, "the removal to end")
			require.NoError(t, done.ctxErr)
			require.NoError(t, done.err)
			require.Equal(t, key, done.key)
		})

		t.Run(variant.name+"/delete fails", func(t *testing.T) {
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptQueueFull})
			rig.objects.failWith = errors.New("object store unavailable")
			resp, body := rig.answer(t)
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			require.JSONEq(t, `{"error":"queue","message":"ingest queue is full"}`, string(body))
			require.Equal(t, "30", resp.Header.Get("Retry-After"))

			awaitSignal(t, rig.objects.started, "the removal to start")
			rig.objects.letDeletesEnd()
			require.ErrorContains(t, awaitSignal(t, rig.objects.finished, "the removal to end").err, "object store unavailable")
			rig.served.Wait()
			require.Contains(t, rig.logs.String(), "remove unaccepted source file")
			require.Contains(t, rig.logs.String(), "object store unavailable")
			require.Len(t, rig.objects.deletions(), 1, "a failed removal is not repeated by the handler")
		})

		t.Run(variant.name+"/shutdown waits for the removal", func(t *testing.T) {
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptQueueFull})
			resp, _ := rig.answer(t)
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			awaitSignal(t, rig.objects.started, "the removal to start")

			stopped := make(chan error, 1)
			go func() { stopped <- rig.server.Config.Shutdown(t.Context()) }()
			select {
			case err := <-stopped:
				require.FailNow(t, "shutdown returned while the removal was running", "%v", err)
			case <-time.After(200 * time.Millisecond):
			}
			rig.objects.letDeletesEnd()
			require.NoError(t, awaitSignal(t, stopped, "shutdown to return"))
			require.Len(t, rig.objects.finished, 1, "the removal had ended when shutdown returned")
		})
	}
}

func TestUploadWithoutRemovalKeepsTheConnection(t *testing.T) {
	for _, variant := range uploadVariants {
		t.Run(variant.name+"/accepted", func(t *testing.T) {
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptAccepted})
			resp, body := rig.answer(t)
			require.Equal(t, http.StatusAccepted, resp.StatusCode)
			require.JSONEq(t, fmt.Sprintf(`{"document_id":%q,"status":"processing"}`, rig.store.acceptedRequests()[0].Document.ID), string(body))
			require.False(t, resp.Close)
			require.Empty(t, resp.Header.Get("Connection"))
			require.True(t, rig.ping(t), "the connection stays open")
			rig.served.Wait()
			require.Empty(t, rig.objects.deletions())
			require.Len(t, rig.objects.uploaded(), 1)
		})

		t.Run(variant.name+"/accepted with the journal", func(t *testing.T) {
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptAccepted, journal: true})
			resp, _ := rig.answer(t)
			require.Equal(t, http.StatusAccepted, resp.StatusCode)
			require.False(t, resp.Close)
			rig.served.Wait()
			require.Empty(t, rig.objects.deletions())
			require.Equal(t, 1, rig.objects.writes())
		})

		for _, tc := range refusedOutcomes {
			if tc.ownedOnly && !variant.owned {
				continue
			}
			t.Run(variant.name+"/refused with the journal/"+tc.name, func(t *testing.T) {
				rig := newUploadRig(t, rigConfig{variant: variant, outcome: tc.outcome, journal: true})
				resp, body := rig.answer(t)
				require.Equal(t, tc.status, resp.StatusCode)
				require.Equal(t, tc.retryAfter, resp.Header.Get("Retry-After"))
				accepts := rig.store.acceptedRequests()
				require.Len(t, accepts, 1)
				require.Equal(t, tc.body(string(accepts[0].Document.ID)), string(body))
				require.False(t, resp.Close, "an upload the journal owns keeps its connection")
				require.Empty(t, resp.Header.Get("Connection"))
				require.True(t, rig.ping(t))

				rig.served.Wait()
				require.Empty(t, rig.objects.deletions(), "reclamation removes the object, never the request")
				require.Equal(t, 1, rig.objects.writes())
				require.Len(t, rig.journal.staged, 1, "the journal row exists")
				require.Equal(t, accepts[0].Document.S3Key, &rig.journal.staged[0].Key)
				require.NotNil(t, accepts[0].SourceUpload)
			})
		}

		t.Run(variant.name+"/refused JSON ingestion", func(t *testing.T) {
			rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptQueueFull})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rig.server.URL+"/ingest", strings.NewReader(`{"content":"a longer synthetic document body"}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := rig.server.Client().Do(req)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			require.False(t, resp.Close)
			require.Empty(t, rig.objects.uploaded())
			require.Empty(t, rig.objects.deletions())
		})
	}
}

func TestUncertainAcceptanceIsAnsweredBeforeTheLookup(t *testing.T) {
	for _, variant := range uploadVariants {
		for _, tc := range []struct {
			name      string
			storedAs  string
			lookupErr error
			removes   bool
		}{
			{"nothing stored", "", nil, true},
			{"replacement's key stored", "other", nil, true},
			{"attempt's key stored", "attempt", nil, false},
			{"state unreadable", "", errors.New("store unreachable"), false},
		} {
			t.Run(variant.name+"/"+tc.name, func(t *testing.T) {
				rig := newUploadRig(t, rigConfig{variant: variant, outcome: domain.AcceptConflict, acceptErr: errors.New("connection lost")})
				rig.store.storedAs, rig.store.lookupErr = tc.storedAs, tc.lookupErr
				rig.store.lookupHold, rig.store.lookupSeen = make(chan struct{}), make(chan struct{}, 1)

				resp, body := rig.answer(t)
				require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
				require.Equal(t, apiErrorBody("unavailable", "document store unavailable"), string(body))
				require.True(t, resp.Close)
				require.False(t, rig.ping(t))

				awaitSignal(t, rig.store.lookupSeen, "the lookup of the stored key")
				require.Empty(t, rig.objects.deletions(), "nothing is removed before the lookup ends")
				rig.store.lookupHold <- struct{}{}
				if tc.removes {
					key := awaitSignal(t, rig.objects.started, "the removal to start")
					rig.objects.letDeletesEnd()
					require.Equal(t, key, awaitSignal(t, rig.objects.finished, "the removal to end").key)
				}
				rig.served.Wait()
				require.Equal(t, 1, rig.store.lookupCount())
				if tc.removes {
					require.Equal(t, rig.objects.uploaded(), rig.objects.deletions())
				} else {
					require.Empty(t, rig.objects.deletions(), "an uncertain acceptance keeps the object")
				}
			})
		}
	}
}

type spyWriter struct {
	header   http.Header
	codes    []int
	body     bytes.Buffer
	flushes  int
	writeErr error
	flushErr error
}

func newSpyWriter() *spyWriter { return &spyWriter{header: http.Header{}} }

func (s *spyWriter) Header() http.Header  { return s.header }
func (s *spyWriter) WriteHeader(code int) { s.codes = append(s.codes, code) }
func (s *spyWriter) Write(p []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return s.body.Write(p)
}

func (s *spyWriter) FlushError() error {
	s.flushes++
	return s.flushErr
}

func TestHeldResponse(t *testing.T) {
	t.Run("writes nothing without a status", func(t *testing.T) {
		w := newSpyWriter()
		held := &heldResponse{ResponseWriter: w}
		held.send(t.Context(), true)
		require.Empty(t, w.codes)
		require.Zero(t, w.body.Len())
		require.Empty(t, w.header)
		require.Zero(t, w.flushes)
	})
	t.Run("sends a complete response and closes the connection when work follows", func(t *testing.T) {
		w := newSpyWriter()
		held := &heldResponse{ResponseWriter: w}
		held.Header().Set("Content-Type", "application/json")
		held.WriteHeader(http.StatusConflict)
		_, err := held.Write([]byte(`{"error":"conflict"}`))
		require.NoError(t, err)
		require.Empty(t, w.codes, "nothing reaches the writer before send")
		held.send(t.Context(), true)
		require.Equal(t, []int{http.StatusConflict}, w.codes)
		require.Equal(t, `{"error":"conflict"}`, w.body.String())
		require.Equal(t, "20", w.header.Get("Content-Length"))
		require.Equal(t, "close", w.header.Get("Connection"))
		require.Equal(t, "application/json", w.header.Get("Content-Type"))
		require.Equal(t, 1, w.flushes)
	})
	t.Run("leaves headers and connection alone when no work follows", func(t *testing.T) {
		w := newSpyWriter()
		held := &heldResponse{ResponseWriter: w}
		held.WriteHeader(http.StatusAccepted)
		_, err := held.Write([]byte("body"))
		require.NoError(t, err)
		held.send(t.Context(), false)
		require.Equal(t, []int{http.StatusAccepted}, w.codes)
		require.Equal(t, "body", w.body.String())
		require.Empty(t, w.header.Get("Content-Length"))
		require.Empty(t, w.header.Get("Connection"))
		require.Zero(t, w.flushes)
	})
	t.Run("keeps the first status and defaults to 200", func(t *testing.T) {
		w := newSpyWriter()
		held := &heldResponse{ResponseWriter: w}
		held.WriteHeader(http.StatusNotFound)
		held.WriteHeader(http.StatusOK)
		_, _ = held.Write([]byte("x"))
		held.send(t.Context(), false)
		require.Equal(t, []int{http.StatusNotFound}, w.codes)

		w = newSpyWriter()
		held = &heldResponse{ResponseWriter: w}
		_, _ = held.Write([]byte("x"))
		held.send(t.Context(), false)
		require.Equal(t, []int{http.StatusOK}, w.codes)
	})
	t.Run("logs a failed write and carries on", func(t *testing.T) {
		logs := &lockedBuffer{}
		testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(logs, nil)))
		for name, w := range map[string]*spyWriter{
			"write": {header: http.Header{}, writeErr: errors.New("connection reset")},
			"flush": {header: http.Header{}, flushErr: errors.New("connection reset")},
		} {
			held := &heldResponse{ResponseWriter: w}
			held.WriteHeader(http.StatusAccepted)
			_, _ = held.Write([]byte("x"))
			require.NotPanics(t, func() { held.send(t.Context(), true) }, name)
		}
		require.Equal(t, 2, strings.Count(logs.String(), "write upload response"))
		require.Contains(t, logs.String(), "connection reset")
	})
}
