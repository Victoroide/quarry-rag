package middleware_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

const (
	gateLimit   = 5 * time.Second
	answerLimit = 6 * time.Second
	// slowWork outlasts the gate limit and stays below the 10 seconds that
	// ingestion has for its own write.
	slowWork = 8 * time.Second
	// recordsEnd outlasts a record that is finished after its answer.
	recordsEnd = 20 * time.Second
)

// hungStore accepts every call and never answers, like a paused database.
type hungStore struct{ domain.ChunkStore }

func (hungStore) CorpusAuthzMode(ctx context.Context) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func (hungStore) RecordSecurityAudit(ctx context.Context, _ domain.SecurityAuditEvent) error {
	<-ctx.Done()
	return ctx.Err()
}

func (hungStore) ResolvePrincipal(ctx context.Context, _, _ string) (domain.Principal, bool, error) {
	<-ctx.Done()
	return domain.Principal{}, false, ctx.Err()
}

// lateStore answers with a match, but only once the caller's limit has passed.
type lateStore struct{ hungStore }

func (lateStore) CorpusAuthzMode(ctx context.Context) (string, error) {
	<-ctx.Done()
	return config.AuthzModeGrants, nil
}

func (lateStore) ResolvePrincipal(ctx context.Context, _, _ string) (domain.Principal, bool, error) {
	<-ctx.Done()
	return domain.Principal{ID: "principal-7", TenantID: "tenant-7"}, true, nil
}

func TestDataRoutesAnswerWhileTheDatabaseHangs(t *testing.T) {
	data, _ := operations(t)
	for _, tc := range []struct {
		name, mode       string
		resolver         middleware.SubjectResolver
		body, retryAfter string
		warning          string
	}{
		{"service", config.AuthzModeService, nil, storeDownBody, "30", "read corpus authorization mode"},
		{"grants, hung from the start", config.AuthzModeGrants, hungStore{}, authzDownBody, "", "record security audit event"},
		{"grants, hung after the lookup", config.AuthzModeGrants, principals{}, authzDownBody, "", "read corpus authorization mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWarnings(t)
			for _, op := range data {
				t.Run(op.method+" "+op.path, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						verifier, bearer := subjectCredential(t, 2*time.Minute)
						router := api.NewRouter(&api.RouterDeps{
							Config:     &config.Config{AuthzMode: tc.mode, ServiceToken: serviceToken},
							ChunkStore: hungStore{}, VectorStore: memory.NewFakeVectorStore(),
							SubjectVerifier: verifier, SubjectResolver: tc.resolver, AuditRecorder: hungStore{},
						})
						logs.Reset()
						start := time.Now()
						rec := send(t, router, op, serviceToken, bearer)
						elapsed := time.Since(start)
						require.GreaterOrEqual(t, elapsed, gateLimit, "a slow database still gets its time")
						require.Less(t, elapsed, answerLimit)
						require.Equal(t, http.StatusServiceUnavailable, rec.Code)
						require.JSONEq(t, tc.body, rec.Body.String())
						require.Equal(t, tc.retryAfter, rec.Result().Header.Get("Retry-After"))
						require.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))
						time.Sleep(recordsEnd)
					})
					require.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
					require.Contains(t, logs.String(), tc.warning)
				})
			}
		})
	}
}

func TestDataRoutesReportACredentialThatExpiresInTheModeRead(t *testing.T) {
	data, _ := operations(t)
	for name, store := range map[string]domain.ChunkStore{"no answer": hungStore{}, "late answer": lateStore{}} {
		for _, op := range data {
			t.Run(name+"/"+op.method+" "+op.path, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const lifetime = 4 * time.Second
					verifier, bearer := subjectCredential(t, lifetime)
					var events []domain.SecurityAuditEvent
					router := api.NewRouter(&api.RouterDeps{
						Config:     &config.Config{AuthzMode: config.AuthzModeGrants, ServiceToken: serviceToken},
						ChunkStore: store, VectorStore: memory.NewFakeVectorStore(),
						SubjectVerifier: verifier, SubjectResolver: principals{},
						// The record ends at its own limit, as it does while the database hangs.
						AuditRecorder: auditFunc(func(ctx context.Context, event domain.SecurityAuditEvent) error {
							events = append(events, event)
							<-ctx.Done()
							return ctx.Err()
						}),
					})
					start := time.Now()
					rec := send(t, router, op, serviceToken, bearer)
					require.GreaterOrEqual(t, time.Since(start), lifetime)
					require.Less(t, time.Since(start), answerLimit, "the read and the record share one limit")
					synctest.Wait()
					require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
					require.JSONEq(t, `{"error":"unauthorized","message":"invalid or missing credentials"}`, rec.Body.String())
					require.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))
					require.Len(t, events, 1)
					require.Equal(t, domain.SecurityAuditEvent{TenantID: events[0].TenantID, PrincipalID: events[0].PrincipalID,
						Action: "subject_auth", Outcome: "deny", Reason: "credential_expired"}, events[0])
					require.NotEmpty(t, events[0].PrincipalID)
					time.Sleep(recordsEnd)
				})
			})
		}
	}
}

type auditFunc func(context.Context, domain.SecurityAuditEvent) error

func (f auditFunc) RecordSecurityAudit(ctx context.Context, event domain.SecurityAuditEvent) error {
	return f(ctx, event)
}

func TestGateRefusesAnAnswerThatComesTooLate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resolver middleware.SubjectResolver
		reader   domain.CorpusModeReader
	}{
		{"principal", lateStore{}, matchingStore{mode: config.AuthzModeGrants}},
		{"mode", principals{}, lateStore{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureWarnings(t)
			synctest.Test(t, func(t *testing.T) {
				verifier, bearer := subjectCredential(t, 2*time.Minute)
				gate := middleware.RequireSubject([]string{serviceToken}, verifier, tc.resolver,
					middleware.RequireAuthzMode(config.AuthzModeGrants, tc.reader, func(http.ResponseWriter, *http.Request) {
						t.Error("a request passed the gate")
					}))
				rec := send(t, gate, operation{http.MethodGet, "/documents"}, serviceToken, bearer)
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.JSONEq(t, authzDownBody, rec.Body.String())
			})
		})
	}
}

func TestTokenThatExpiresWhileTheDatabaseHangsIsRefused(t *testing.T) {
	for _, lifetime := range []time.Duration{time.Second, 3 * time.Second, 5 * time.Second} {
		t.Run(lifetime.String(), func(t *testing.T) {
			captureWarnings(t)
			synctest.Test(t, func(t *testing.T) {
				verifier, bearer := subjectCredential(t, lifetime)
				gate := middleware.RequireSubjectWithAudit([]string{serviceToken}, verifier, hungStore{}, hungStore{},
					func(http.ResponseWriter, *http.Request) { t.Error("a request passed the gate") })
				start := time.Now()
				rec := send(t, gate, operation{http.MethodGet, "/documents"}, serviceToken, bearer)
				elapsed := time.Since(start)
				require.Less(t, elapsed, answerLimit)
				require.LessOrEqual(t, elapsed, lifetime+2*time.Second, "the lookup ends with the token, before the audit record")
				require.Equal(t, http.StatusUnauthorized, rec.Code)
				require.JSONEq(t, `{"error":"unauthorized","message":"invalid or missing credentials"}`, rec.Body.String())
				time.Sleep(recordsEnd)
			})
		})
	}
}

// lookupAfter answers the principal lookup after a delay.
type lookupAfter struct {
	delay time.Duration
	found bool
	err   error
}

func (l lookupAfter) ResolvePrincipal(context.Context, string, string) (domain.Principal, bool, error) {
	time.Sleep(l.delay)
	return domain.Principal{}, l.found, l.err
}

func TestARefusalWaitsForItsRecordUnlessTheLookupUsedTheTime(t *testing.T) {
	const slowLookup = 4900 * time.Millisecond
	for _, tc := range []struct {
		name   string
		lookup middleware.SubjectResolver
		status int
		want   time.Duration
	}{
		{"unknown principal, slow lookup", lookupAfter{delay: slowLookup}, http.StatusForbidden, slowLookup + 2*time.Second},
		{"lookup fails at once", lookupAfter{err: errOutage}, http.StatusServiceUnavailable, 2 * time.Second},
		{"lookup runs out of time", hungStore{}, http.StatusServiceUnavailable, gateLimit + 500*time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWarnings(t)
			synctest.Test(t, func(t *testing.T) {
				verifier, bearer := subjectCredential(t, 2*time.Minute)
				answered := make(chan struct{})
				stored := false
				gate := middleware.RequireSubjectWithAudit([]string{serviceToken}, verifier, tc.lookup,
					auditFunc(func(ctx context.Context, _ domain.SecurityAuditEvent) error {
						select {
						case <-answered:
							stored = true
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}),
					func(http.ResponseWriter, *http.Request) { t.Error("a request passed the gate") })
				start := time.Now()
				rec := send(t, gate, operation{http.MethodGet, "/documents"}, serviceToken, bearer)
				require.Equal(t, tc.status, rec.Code)
				require.Equal(t, tc.want, time.Since(start))
				close(answered)
				synctest.Wait()
				require.True(t, stored, "the record is stored after the answer")
			})
			require.Empty(t, logs.String(), "a stored record needs no warning")
		})
	}
}

// matchingStore passes the gate and then works slowly on every write.
type matchingStore struct {
	domain.ChunkStore
	mode string
}

func (s matchingStore) CorpusAuthzMode(context.Context) (string, error) { return s.mode, nil }

func (matchingStore) AcceptDocument(ctx context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	return domain.AcceptResult{Outcome: domain.AcceptAccepted, DocumentID: req.Document.ID}, work(ctx)
}

func (matchingStore) DeletionActive(context.Context) (bool, error) { return true, nil }

func (matchingStore) DeleteWithCleanup(ctx context.Context, _ domain.DocumentID, _ domain.DeleteOperations) error {
	return work(ctx)
}

type slowEmbedder struct{ domain.EmbeddingProvider }

func (e slowEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := work(ctx); err != nil {
		return nil, err
	}
	return e.EmbeddingProvider.Embed(ctx, text)
}

func work(ctx context.Context) error {
	select {
	case <-time.After(slowWork):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWorkAfterTheGateOutlastsItsLimit(t *testing.T) {
	for op, status := range map[operation]int{
		{http.MethodPost, "/query"}:                     http.StatusOK,
		{http.MethodPost, "/ingest"}:                    http.StatusAccepted,
		{http.MethodDelete, "/documents/" + documentID}: http.StatusOK,
	} {
		t.Run(op.method+" "+op.path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := &config.Config{
					AuthzMode: config.AuthzModeService, ServiceToken: serviceToken, FakeMode: true, BedrockFallbackModel: "offline",
					MaxUploadBytes: 1 << 20, MaxChunksPerQuery: 10, WorkerQueueSize: 10, ExtractConcurrency: 1, QueryTimeout: time.Minute,
				}
				ambassador := llm.NewAmbassador(cfg)
				ambassador.SetClient(llm.NewFakeConverser())
				vectors := memory.NewFakeVectorStore()
				router := api.NewRouter(&api.RouterDeps{
					Config: cfg, ChunkStore: matchingStore{mode: config.AuthzModeService}, VectorStore: vectors, PineconeDriver: vectors,
					Retriever: retriever.NewRetriever(vectors, slowEmbedder{embedder.NewFakeEmbedder(256)}, 0.7, 10), Ambassador: ambassador,
				})
				start := time.Now()
				req := httptest.NewRequestWithContext(t.Context(), op.method, op.path, strings.NewReader(gateRequestBody(op)))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Service-Token", serviceToken)
				req.Header.Set("X-Document-Incarnation", documentID)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				require.Equal(t, status, rec.Code, rec.Body.String())
				require.GreaterOrEqual(t, time.Since(start), slowWork)
			})
		})
	}
}

func gateRequestBody(op operation) string {
	if op.path == "/ingest" {
		return `{"content":"text"}`
	}
	return `{"query":"private-question"}`
}

func TestHandlerDoesNotInheritTheGateLimit(t *testing.T) {
	handle := func(want time.Duration) http.HandlerFunc {
		start := time.Now()
		return func(w http.ResponseWriter, r *http.Request) {
			deadline, _ := r.Context().Deadline()
			require.Equal(t, want, deadline.Sub(start))
			require.NoError(t, work(r.Context()))
			w.WriteHeader(http.StatusNoContent)
		}
	}
	// send gives up after one minute, which is the only other limit here.
	t.Run("service", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := middleware.RequireServiceTokens([]string{serviceToken},
				middleware.RequireAuthzMode(config.AuthzModeService, matchingStore{mode: config.AuthzModeService}, handle(time.Minute)))
			rec := send(t, gate, operation{http.MethodPost, "/query"}, serviceToken, "")
			require.Equal(t, http.StatusNoContent, rec.Code)
		})
	})
	t.Run("grants keeps the token expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			verifier, bearer := subjectCredential(t, 30*time.Second)
			gate := middleware.RequireSubject([]string{serviceToken}, verifier, principals{},
				middleware.RequireAuthzMode(config.AuthzModeGrants, matchingStore{mode: config.AuthzModeGrants}, handle(30*time.Second)))
			rec := send(t, gate, operation{http.MethodPost, "/query"}, serviceToken, bearer)
			require.Equal(t, http.StatusNoContent, rec.Code)
		})
	})
}
