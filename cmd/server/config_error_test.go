package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

func TestRunNamesSettingInGrantsConfigErrors(t *testing.T) {
	expiredPath := writeExpiredTrustFixture(t)
	badTrustPath := filepath.Join(t.TempDir(), "bad-trust-canary.json")
	require.NoError(t, os.WriteFile(badTrustPath, []byte(`{`), 0o600))
	missingTrustPath := filepath.Join(t.TempDir(), "missing-trust-canary.json")

	cases := []struct {
		name      string
		env       map[string]string
		wantName  string
		forbidden []string
	}{
		{
			name:      "invalid authz mode",
			env:       map[string]string{"AUTHZ_MODE": "grant-canary"},
			wantName:  "AUTHZ_MODE",
			forbidden: []string{"grant-canary"},
		},
		{
			name:     "fake mode enabled",
			env:      map[string]string{"GO_RAG_FAKE_MODE": "true"},
			wantName: "GO_RAG_FAKE_MODE",
		},
		{
			name:     "missing service tokens",
			env:      map[string]string{"SERVICE_TOKEN": "", "SERVICE_TOKENS": ""},
			wantName: "SERVICE_TOKEN",
		},
		{
			name:     "content dedup enabled",
			env:      map[string]string{"INGEST_CONTENT_DEDUP": "collection"},
			wantName: "INGEST_CONTENT_DEDUP",
		},
		{
			name:     "content dedup unset",
			env:      map[string]string{"INGEST_CONTENT_DEDUP": ""},
			wantName: "INGEST_CONTENT_DEDUP",
		},
		{
			name:     "vector store invalid",
			env:      map[string]string{"VECTOR_STORE": "memory-canary"},
			wantName: "VECTOR_STORE",
			forbidden: []string{
				"memory-canary",
			},
		},
		{
			name:     "content capture enabled",
			env:      map[string]string{"OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT": "true"},
			wantName: "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT",
		},
		{
			name:      "evaluation collection prefix set",
			env:       map[string]string{"EVALUATION_COLLECTION_PREFIX": "eval-canary"},
			wantName:  "EVALUATION_COLLECTION_PREFIX",
			forbidden: []string{"eval-canary"},
		},
		{
			name:      "invalid issuer",
			env:       map[string]string{"AUTHZ_ISSUER": (&url.URL{Scheme: "http", Host: "issuer-canary.invalid"}).String()},
			wantName:  "AUTHZ_ISSUER",
			forbidden: []string{"issuer-canary.invalid"},
		},
		{
			name:     "missing audience",
			env:      map[string]string{"AUTHZ_AUDIENCE": ""},
			wantName: "AUTHZ_AUDIENCE",
		},
		{
			name:     "missing jwks path",
			env:      map[string]string{"AUTHZ_JWKS_FILE": ""},
			wantName: "AUTHZ_JWKS_FILE",
		},
		{
			name:      "absent jwks file",
			env:       map[string]string{"AUTHZ_JWKS_FILE": missingTrustPath},
			wantName:  "AUTHZ_JWKS_FILE",
			forbidden: []string{"missing-trust-canary.json", missingTrustPath},
		},
		{
			name:      "expired jwks file",
			env:       map[string]string{"AUTHZ_JWKS_FILE": expiredPath},
			wantName:  "AUTHZ_JWKS_FILE",
			forbidden: []string{expiredPath},
		},
		{
			name:      "malformed jwks file",
			env:       map[string]string{"AUTHZ_JWKS_FILE": badTrustPath},
			wantName:  "AUTHZ_JWKS_FILE",
			forbidden: []string{"bad-trust-canary.json", badTrustPath},
		},
		{
			name:      "duration parser error",
			env:       map[string]string{"QUERY_TIMEOUT": "2x-canary"},
			wantName:  "QUERY_TIMEOUT",
			forbidden: []string{"2x-canary", "invalid duration", "time:"},
		},
		{
			name:      "integer parser error",
			env:       map[string]string{"WORKER_QUEUE_SIZE": "int-canary"},
			wantName:  "WORKER_QUEUE_SIZE",
			forbidden: []string{"int-canary", "strconv", "parsing"},
		},
		{
			name:      "integer range error omits value",
			env:       map[string]string{"WORKER_QUEUE_SIZE": "999999"},
			wantName:  "WORKER_QUEUE_SIZE",
			forbidden: []string{"999999", "got"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configureFatalStartupTest(t)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			err := run()
			require.Error(t, err)
			msg := err.Error()
			require.True(t, len(msg) > len("startup: configuration: "), "got %q", msg)
			require.NotEqual(t, "startup: configuration: operation failed", msg)
			require.Contains(t, msg, "startup: configuration: ")
			require.Contains(t, msg, tc.wantName)
			for _, bad := range tc.forbidden {
				require.NotContains(t, msg, bad)
			}
		})
	}
}

func writeExpiredTrustFixture(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "expired-trust-canary.json")
	trust, err := json.Marshal(struct {
		ExpiresAt time.Time         `json:"expires_at"`
		Keys      []jose.JSONWebKey `json:"keys"`
	}{
		ExpiresAt: time.Now().Add(-5 * time.Minute),
		Keys:      []jose.JSONWebKey{{Key: key.Public(), KeyID: "expired-test"}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, trust, 0o600))
	return path
}

func TestGrantsStartupConfigErrorsNeverLeakMarkerForAnySetting(t *testing.T) {
	const marker = "quarry-startup-marker-940"
	keys := discoverConfigKeysFromPackage(t, filepath.Join("..", "..", "internal", "config"))
	require.Greater(t, len(keys), 80, "expected all configuration settings to be discovered")

	// Set up one valid grants-mode base environment so subtests do not each
	// generate a fresh 2048-bit RSA key.
	configureFatalStartupTest(t)
	t.Setenv("SERVICE_TOKEN", "0123456789abcdef0123456789abcdef")

	grants := tracing.WithRedactIdentifiers(t.Context(), true)
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, marker)
			_, err := config.Load()
			if err == nil {
				return
			}
			safe := fatalErrorForTelemetry(grants, fatalConfiguration, fmt.Errorf("startup: configuration error: %w", err))
			require.Error(t, safe)
			msg := safe.Error()
			require.True(t, strings.HasPrefix(msg, "startup: configuration: "), "got %q", msg)
			require.NotEqual(t, "startup: configuration: operation failed", msg, "setting %s collapsed to operation failed", key)
			require.NotContains(t, msg, marker)
		})
	}

	t.Run("non-config stage ignores config.Error", func(t *testing.T) {
		cfgErr := &config.Error{Safe: "WORKER_QUEUE_SIZE must be an integer", Full: "config: bad"}
		require.EqualError(t, fatalErrorForTelemetry(grants, fatalPostgres, cfgErr), "startup: postgres: operation failed")
		require.EqualError(t, fatalErrorForTelemetry(grants, fatalConfiguration, errors.New("raw "+marker)), "startup: configuration: operation failed")
	})
}

func discoverConfigKeysFromPackage(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	fset := token.NewFileSet()
	seen := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		require.NoError(t, parseErr)
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil || len(val) < 3 || !strings.Contains(val, "_") {
				return true
			}
			for i := range len(val) {
				b := val[i]
				if (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '_' {
					return true
				}
			}
			if val[0] >= 'A' && val[0] <= 'Z' {
				seen[val] = struct{}{}
			}
			return true
		})
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
