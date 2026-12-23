package middleware

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

const reasonServiceToken = "service-secret"

type refusedToken struct{ name, reason, token string }

// refusedTokens returns a verifier and one or more tokens for each reason. The
// claim values start with "chosen", so a record that repeats one is found.
func refusedTokens(t testing.TB) (*subjectauth.Verifier, []refusedToken) {
	t.Helper()
	issuer := (&url.URL{Scheme: "https", Host: "issuer.example"}).String()
	trusted, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	retired, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	trust, err := json.Marshal(map[string]any{
		"expires_at": time.Now().Add(time.Hour),
		"keys":       []jose.JSONWebKey{{Key: trusted.Public(), KeyID: "current"}},
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "trust.json")
	require.NoError(t, os.WriteFile(path, trust, 0o600))
	verifier, err := subjectauth.NewVerifier(issuer, "quarry", path)
	require.NoError(t, err)

	now := time.Now().Unix()
	sign := func(key *rsa.PrivateKey, header, claims map[string]any) string {
		fields := map[string]any{"alg": "RS256", "typ": "at+jwt", "kid": "current"}
		body := map[string]any{"iss": issuer, "aud": "quarry", "sub": "chosen-subject", "client_id": "chosen-client",
			"jti": "chosen-id", "iat": now, "exp": now + 240}
		for name, value := range header {
			fields[name] = value
		}
		for name, value := range claims {
			body[name] = value
		}
		part := func(value any) string {
			raw, marshalErr := json.Marshal(value)
			require.NoError(t, marshalErr)
			return base64.RawURLEncoding.EncodeToString(raw)
		}
		input := part(fields) + "." + part(body)
		digest := sha256.Sum256([]byte(input))
		signature, signErr := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		require.NoError(t, signErr)
		return input + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	header := func(name string, value any) string { return sign(trusted, map[string]any{name: value}, nil) }
	claims := func(values map[string]any) string { return sign(trusted, nil, values) }
	return verifier, []refusedToken{
		{"not a token", "malformed_token", "chosen-text"},
		{"embedded key", "invalid_token_header", header("jwk", map[string]any{})},
		{"no key id", "invalid_token_header", header("kid", "")},
		{"other algorithm", "algorithm_not_allowed", header("alg", "PS256")},
		{"ID token", "wrong_token_type", header("typ", "JWT")},
		{"retired key", "untrusted_signature", sign(retired, map[string]any{"kid": "retired"}, nil)},
		{"other key under a current key id", "untrusted_signature", sign(retired, nil, nil)},
		{"no subject", "invalid_claims", claims(map[string]any{"sub": ""})},
		{"issue time as text", "invalid_claims", claims(map[string]any{"iat": "chosen-time"})},
		{"other issuer", "wrong_issuer", claims(map[string]any{"iss": issuer + "/chosen"})},
		{"other audience", "wrong_audience", claims(map[string]any{"aud": "chosen-audience"})},
		{"every claim is wrong", "wrong_issuer", claims(map[string]any{"iss": "chosen", "aud": "chosen", "sub": "", "exp": now - 120})},
		{"audience and later claims are wrong", "wrong_audience", claims(map[string]any{"aud": "chosen", "sub": "", "exp": now - 120})},
		{"too long a lifetime", "invalid_lifetime", claims(map[string]any{"exp": now + 3600})},
		{"clock ahead", "not_yet_valid", claims(map[string]any{"iat": now + 120, "exp": now + 180})},
		{"not before in the future", "not_yet_valid", claims(map[string]any{"nbf": now + 120})},
		{"clock behind", "credential_expired", claims(map[string]any{"iat": now - 180, "exp": now - 120})},
		{"expired within the admission skew", "credential_expired", claims(map[string]any{"iat": now - 60, "exp": now - 1})},
	}
}

func refuseToken(ctx context.Context, h http.HandlerFunc, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/documents", http.NoBody)
	req.Header.Set("X-Service-Token", reasonServiceToken)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestRefusedTokenRecordsReasonAndAnswersAlike(t *testing.T) {
	verifier, refused := refusedTokens(t)
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&logs, nil))))
	var recorded []domain.SecurityAuditEvent
	auditor := auditRecorderFunc(func(_ context.Context, event domain.SecurityAuditEvent) error {
		recorded = append(recorded, event)
		return errors.New("audit unavailable")
	})
	resolver := subjectLookupFunc(func(context.Context, string, string) (domain.Principal, bool, error) {
		t.Error("principal lookup must not run for a refused token")
		return domain.Principal{}, false, nil
	})
	h := RequireSubjectWithAudit([]string{reasonServiceToken}, verifier, resolver, auditor, func(http.ResponseWriter, *http.Request) {
		t.Error("handler must not run")
	})
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			recorded = nil
			logs.Reset()
			rec := refuseToken(t.Context(), h, tc.token)
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.JSONEq(t, `{"error":"unauthorized","message":"invalid or missing credentials"}`, rec.Body.String())
			require.Equal(t, http.Header{
				"Cache-Control": {"private, no-store"}, "Content-Type": {"application/json"},
			}, rec.Header())
			require.Equal(t, []domain.SecurityAuditEvent{{Action: "subject_auth", Outcome: "deny", Reason: tc.reason}}, recorded)
			require.NotContains(t, logs.String(), "chosen")
			for part := range strings.SplitSeq(tc.token, ".") {
				require.NotContains(t, logs.String(), part)
			}
		})
	}
}

func BenchmarkRefusedToken(b *testing.B) {
	verifier, refused := refusedTokens(b)
	auditor := auditRecorderFunc(func(context.Context, domain.SecurityAuditEvent) error { return nil })
	resolver := subjectLookupFunc(func(context.Context, string, string) (domain.Principal, bool, error) {
		return domain.Principal{}, false, nil
	})
	h := RequireSubjectWithAudit([]string{reasonServiceToken}, verifier, resolver, auditor, func(http.ResponseWriter, *http.Request) {})
	for _, tc := range refused {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				refuseToken(b.Context(), h, tc.token)
			}
		})
	}
}
