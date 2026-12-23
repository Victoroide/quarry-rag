package middleware_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

const (
	serviceToken   = "service-secret"
	documentID     = "8f1d45e9-1111-4444-8888-abcdef123456"
	outageDetail   = "dial tcp 10.0.0.7:5432: connection refused"
	storeDownBody  = `{"error":"unavailable","message":"document store unavailable"}`
	authzDownBody  = `{"error":"unavailable","message":"authorization unavailable"}`
	dataRouteCount = 7
)

var errOutage = errors.New(outageDetail)

// downStore fails every read of the service database. The embedded nil store
// makes a request that passes the gate panic, which the router answers with 500.
type downStore struct{ domain.ChunkStore }

func (downStore) Ping(context.Context) error                      { return errOutage }
func (downStore) CorpusAuthzMode(context.Context) (string, error) { return "", errOutage }
func (downStore) DeletionActive(context.Context) (bool, error)    { return false, errOutage }
func (downStore) RecordSecurityAudit(context.Context, domain.SecurityAuditEvent) error {
	return errOutage
}

func (downStore) DeleteWithCleanup(context.Context, domain.DocumentID, domain.DeleteOperations) error {
	return errOutage
}

type principals struct{ err error }

func (p principals) ResolvePrincipal(context.Context, string, string) (domain.Principal, bool, error) {
	return domain.Principal{ID: "principal-7", TenantID: "tenant-7"}, p.err == nil, p.err
}

type operation struct{ method, path string }

// operations lists every documented operation, so a new route is checked too.
func operations(t *testing.T) (data, other []operation) {
	t.Helper()
	raw, err := os.ReadFile("../../../docs/openapi.yaml")
	require.NoError(t, err)
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	for path, item := range doc.Paths {
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			if _, ok := item[method]; !ok {
				continue
			}
			op := operation{strings.ToUpper(method), strings.ReplaceAll(path, "{doc_id}", documentID)}
			open := slices.Contains([]string{"/health", "/livez", "/readyz", "/deletion-mode"}, path)
			if open || strings.HasPrefix(path, "/evaluation/") {
				other = append(other, op)
			} else {
				data = append(data, op)
			}
		}
	}
	require.Len(t, data, dataRouteCount)
	return data, other
}

func TestDataRoutesDocumentTheRetryDelay(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/openapi.yaml")
	require.NoError(t, err)
	type reference struct {
		Ref string `yaml:"$ref"`
	}
	var doc struct {
		Paths      map[string]map[string]any `yaml:"paths"`
		Components struct {
			Responses map[string]struct {
				Headers map[string]any `yaml:"headers"`
			} `yaml:"responses"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	data, _ := operations(t)
	for _, op := range data {
		item := doc.Paths[strings.ReplaceAll(op.path, documentID, "{doc_id}")]
		encoded, err := yaml.Marshal(item[strings.ToLower(op.method)])
		require.NoError(t, err)
		var documented struct {
			Responses map[string]reference `yaml:"responses"`
		}
		require.NoError(t, yaml.Unmarshal(encoded, &documented))
		name := strings.TrimPrefix(documented.Responses["503"].Ref, "#/components/responses/")
		require.Contains(t, doc.Components.Responses[name].Headers, "Retry-After", "%s %s", op.method, op.path)
	}
}

func send(t *testing.T, router http.Handler, op operation, token, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	// A caller that gives up turns a missing server limit into a slow answer.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, op.method, op.path, strings.NewReader(`{"content":"text","query":"private-question"}`))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Service-Token", token)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))))
	return &buf
}

func TestServiceModeRoutesNameTheUnavailableStore(t *testing.T) {
	data, other := operations(t)
	logs := captureWarnings(t)
	router := api.NewRouter(&api.RouterDeps{
		Config:     &config.Config{AuthzMode: config.AuthzModeService, ServiceToken: serviceToken},
		ChunkStore: downStore{}, VectorStore: memory.NewFakeVectorStore(),
	})
	for _, op := range data {
		t.Run(op.method+" "+op.path, func(t *testing.T) {
			for _, token := range []string{"", "wrong"} {
				logs.Reset()
				rec := send(t, router, op, token, "")
				require.Equal(t, http.StatusUnauthorized, rec.Code)
				require.Empty(t, rec.Result().Header.Get("Retry-After"))
				require.NotContains(t, rec.Body.String(), "store")
				require.Empty(t, logs.String(), "an unauthenticated caller must not reach the store")
			}
			rec := send(t, router, op, serviceToken, "")
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.JSONEq(t, storeDownBody, rec.Body.String())
			require.Equal(t, "30", rec.Result().Header.Get("Retry-After"))
			require.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))
			require.Equal(t, 1, strings.Count(logs.String(), outageDetail))
		})
	}
	for _, op := range slices.Concat(data, other) {
		rec := send(t, router, op, serviceToken, "")
		require.NotContains(t, strings.ToLower(rec.Body.String()), "authoriz", "%s %s", op.method, op.path)
		require.NotContains(t, rec.Body.String(), outageDetail, "%s %s", op.method, op.path)
	}
}

func TestGrantsModeRoutesKeepTheirAnswer(t *testing.T) {
	data, _ := operations(t)
	verifier, bearer := subjectCredential(t, 2*time.Minute)
	for _, outage := range []struct {
		name     string
		lookup   error
		wantWarn string
	}{
		{"mode unreadable", nil, "read corpus authorization mode"},
		{"principal lookup and audit fail", errOutage, "record security audit event"},
	} {
		t.Run(outage.name, func(t *testing.T) {
			logs := captureWarnings(t)
			router := api.NewRouter(&api.RouterDeps{
				Config:     &config.Config{AuthzMode: config.AuthzModeGrants, ServiceToken: serviceToken},
				ChunkStore: downStore{}, VectorStore: memory.NewFakeVectorStore(),
				SubjectVerifier: verifier, SubjectResolver: principals{outage.lookup}, AuditRecorder: downStore{},
			})
			for _, op := range data {
				t.Run(op.method+" "+op.path, func(t *testing.T) {
					logs.Reset()
					rec := send(t, router, op, serviceToken, bearer)
					require.Equal(t, http.StatusServiceUnavailable, rec.Code)
					require.JSONEq(t, authzDownBody, rec.Body.String())
					require.Empty(t, rec.Result().Header.Get("Retry-After"))
					require.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))
					require.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
					require.Contains(t, logs.String(), outage.wantWarn)
					for _, secret := range []string{serviceToken, bearer, documentID, "private-question", "principal-7", "tenant-7", outageDetail} {
						require.NotContains(t, logs.String(), secret)
					}
				})
			}
		})
	}
}

func subjectCredential(t *testing.T, lifetime time.Duration) (verifier *subjectauth.Verifier, bearer string) {
	t.Helper()
	issuer := (&url.URL{Scheme: "https", Host: "issuer.example"}).String()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	trust, err := json.Marshal(map[string]any{
		"expires_at": now.Add(time.Hour), "keys": []jose.JSONWebKey{{Key: key.Public(), KeyID: "first"}},
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "trust.json")
	require.NoError(t, os.WriteFile(path, trust, 0o600))
	verifier, err = subjectauth.NewVerifier(issuer, "quarry", path)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", "first"))
	require.NoError(t, err)
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "aud": "quarry", "sub": "fixture-subject", "client_id": "fixture-app",
		"jti": "fixture-token", "iat": now.Unix(), "exp": now.Add(lifetime).Unix(),
	})
	require.NoError(t, err)
	signed, err := signer.Sign(claims)
	require.NoError(t, err)
	bearer, err = signed.CompactSerialize()
	require.NoError(t, err)
	return verifier, bearer
}
