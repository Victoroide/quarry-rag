package config

import (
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

	"github.com/stretchr/testify/require"
)

// discoverConfigEnvKeys parses all non-test Go files in internal/config and
// collects every uppercase environment variable key referenced in configuration
// loading.
func discoverConfigEnvKeys(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	seen := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, parseErr)
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				collectEnvCallKey(node, seen)
			case *ast.CompositeLit:
				collectEnvSliceKeys(node, seen)
			}
			return true
		})
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func collectEnvCallKey(call *ast.CallExpr, seen map[string]struct{}) {
	var fnName string
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		fnName = fn.Name
	case *ast.SelectorExpr:
		if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "os" && fn.Sel.Name == "Getenv" {
			fnName = "os.Getenv"
		}
	}
	switch fnName {
	case "os.Getenv", "envOrDefault", "envIntOrDefault", "envInt64OrDefault",
		"envFloat64OrDefault", "envDurationOrDefault", "envBoolOrDefault":
		if len(call.Args) == 0 {
			return
		}
		if key, ok := stringLitValue(call.Args[0]); ok && isEnvKey(key) {
			seen[key] = struct{}{}
		}
	}
}

func collectEnvSliceKeys(lit *ast.CompositeLit, seen map[string]struct{}) {
	for _, elt := range lit.Elts {
		if key, ok := stringLitValue(elt); ok && isEnvKey(key) {
			seen[key] = struct{}{}
			continue
		}
		inner, ok := elt.(*ast.CompositeLit)
		if !ok || len(inner.Elts) == 0 {
			continue
		}
		if key, ok := stringLitValue(inner.Elts[0]); ok && isEnvKey(key) {
			seen[key] = struct{}{}
		}
	}
}

func stringLitValue(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	val, err := strconv.Unquote(lit.Value)
	return val, err == nil
}

func isEnvKey(s string) bool {
	if len(s) < 3 || !strings.Contains(s, "_") {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '_' {
			return false
		}
	}
	return s[0] >= 'A' && s[0] <= 'Z'
}

func TestEveryConfigSettingNeverLeaksMarkerInSafeError(t *testing.T) {
	const marker = "quarry-secret-marker-940"
	keys := discoverConfigEnvKeys(t)
	require.Greater(t, len(keys), 80, "expected to discover all configuration settings, got %d", len(keys))

	validJWKS := writeValidJWKSFixture(t, time.Now().UTC().Add(time.Hour))
	forbiddenParsers := []string{
		"strconv", "parsing", "invalid duration", "no such file",
		"invalid character", "unexpected EOF", "unknown or duplicate",
		"invalid DOCX story", "got ",
	}

	assertSafe := func(t *testing.T, err error, forbidden ...string) {
		t.Helper()
		if err == nil {
			return
		}
		safe, ok := SafeError(err)
		require.True(t, ok, "config error must carry a safe setting-and-rule message: %v", err)
		require.NotContains(t, safe, marker)
		for _, text := range forbiddenParsers {
			require.NotContains(t, safe, text, "safe error must omit parser/detail text: %q", safe)
		}
		for _, bad := range forbidden {
			require.NotContains(t, safe, bad, "safe error must omit configured value/path/address: %q", safe)
		}
	}

	// Pass 1: put the marker directly into every single configuration setting.
	for _, key := range keys {
		t.Run("raw/"+key, func(t *testing.T) {
			configureValidGrantsEnv(t, validJWKS)
			t.Setenv(key, marker)
			_, err := Load()
			assertSafe(t, err)
		})
	}

	// Pass 2: trigger every conditional, path, address, parser, and range
	// validation using inputs that embed the marker or sensitive values.
	badRoutingJSON := filepath.Join(t.TempDir(), marker+"-routing.json")
	require.NoError(t, os.WriteFile(badRoutingJSON, []byte(`{"schema_version":1,"profiles":[{"version":"v1","provider":"`+marker+`","model":"m","dimensions":10,"metric":"cosine","margin":0.1}]}`), 0o600))
	badEmbeddingJSON := filepath.Join(t.TempDir(), marker+"-embedding.json")
	require.NoError(t, os.WriteFile(badEmbeddingJSON, []byte(`{`+marker), 0o600))
	pinnedModel := "verifier@sha256:" + strings.Repeat("a", 64)
	localURL := (&url.URL{Scheme: "http", Host: "127.0.0.1:1"}).String()
	rerankLocalURL := (&url.URL{Scheme: "http", Host: "127.0.0.1:8090"}).String()
	markerQueryURL := (&url.URL{Scheme: "http", Host: marker + ".invalid", Path: "/path", RawQuery: "q=1"}).String()
	unparsableURL := (&url.URL{Scheme: "https", Host: marker + ":port"}).String()
	markerPlainURL := (&url.URL{Scheme: "http", Host: marker + ".invalid", Path: "/v1"}).String()

	triggered := []struct {
		name      string
		env       map[string]string
		wantName  string
		forbidden []string
	}{
		{
			name:     "DATABASE_SCHEMA pg_ prefix",
			env:      map[string]string{"DATABASE_SCHEMA": "pg_" + marker},
			wantName: "DATABASE_SCHEMA",
		},
		{
			name:     "DATABASE_SCHEMA leading space",
			env:      map[string]string{"DATABASE_SCHEMA": " " + marker},
			wantName: "DATABASE_SCHEMA",
		},
		{
			name:     "SERVICE_TOKEN whitespace",
			env:      map[string]string{"SERVICE_TOKEN": "bad " + marker},
			wantName: "SERVICE_TOKEN",
		},
		{
			name:     "SERVICE_TOKENS whitespace",
			env:      map[string]string{"SERVICE_TOKENS": "bad " + marker},
			wantName: "SERVICE_TOKENS",
		},
		{
			name: "BEDROCK_GUARDRAIL_ID whitespace",
			env: map[string]string{
				"LLM_PROVIDER":              "bedrock",
				"BEDROCK_GUARDRAIL_ID":      "bad " + marker,
				"BEDROCK_GUARDRAIL_VERSION": "1",
			},
			wantName: "BEDROCK_GUARDRAIL_ID",
		},
		{
			name: "BEDROCK_GUARDRAIL_VERSION invalid",
			env: map[string]string{
				"LLM_PROVIDER":              "bedrock",
				"BEDROCK_GUARDRAIL_ID":      "guardrail",
				"BEDROCK_GUARDRAIL_VERSION": marker,
			},
			wantName: "BEDROCK_GUARDRAIL_VERSION",
		},
		{
			name: "BEDROCK_GUARDRAIL with openai",
			env: map[string]string{
				"LLM_PROVIDER":              "openai",
				"OPENAI_BASE_URL":           localURL,
				"OPENAI_CHAT_MODEL":         "chat",
				"BEDROCK_GUARDRAIL_ID":      marker,
				"BEDROCK_GUARDRAIL_VERSION": "1",
			},
			wantName: "BEDROCK_GUARDRAIL_ID",
		},
		{
			name:     "RERANK_MODEL_ARN invalid",
			env:      map[string]string{"RERANK_MODEL_ARN": "arn:bad " + marker},
			wantName: "RERANK_MODEL_ARN",
		},
		{
			name:     "RERANK_BASE_URL with query",
			env:      map[string]string{"RERANK_BASE_URL": markerQueryURL, "RERANK_MODEL": "m"},
			wantName: "RERANK_BASE_URL",
		},
		{
			name:     "RERANK_MODEL whitespace",
			env:      map[string]string{"RERANK_BASE_URL": rerankLocalURL, "RERANK_MODEL": "bad " + marker},
			wantName: "RERANK_MODEL",
		},
		{
			name:     "RERANK_API_KEY whitespace",
			env:      map[string]string{"RERANK_BASE_URL": rerankLocalURL, "RERANK_MODEL": "m", "RERANK_API_KEY": "bad " + marker},
			wantName: "RERANK_API_KEY",
		},
		{
			name:     "OPENAI_BASE_URL invalid",
			env:      map[string]string{"LLM_PROVIDER": "openai", "OPENAI_BASE_URL": markerQueryURL, "OPENAI_CHAT_MODEL": "chat"},
			wantName: "OPENAI_BASE_URL",
		},
		{
			name:     "OPENAI_API_KEY whitespace",
			env:      map[string]string{"LLM_PROVIDER": "openai", "OPENAI_BASE_URL": localURL, "OPENAI_CHAT_MODEL": "chat", "OPENAI_API_KEY": "bad " + marker},
			wantName: "OPENAI_API_KEY",
		},
		{
			name:     "OPENAI_CHAT_MODEL control char",
			env:      map[string]string{"LLM_PROVIDER": "openai", "OPENAI_BASE_URL": localURL, "OPENAI_CHAT_MODEL": marker + "\n"},
			wantName: "OPENAI_CHAT_MODEL",
		},
		{
			name:     "OPENAI_EMBEDDING_MODEL control char",
			env:      map[string]string{"EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": localURL, "OPENAI_EMBEDDING_MODEL": marker + "\n"},
			wantName: "OPENAI_EMBEDDING_MODEL",
		},
		{
			name:     "OPENAI_EMBEDDING_BASE_URL invalid",
			env:      map[string]string{"EMBEDDING_PROVIDER": "openai", "OPENAI_EMBEDDING_BASE_URL": markerQueryURL, "OPENAI_EMBEDDING_MODEL": "embed"},
			wantName: "OPENAI_EMBEDDING_BASE_URL",
		},
		{
			name:     "OPENAI_EMBEDDING_API_KEY whitespace",
			env:      map[string]string{"EMBEDDING_PROVIDER": "openai", "OPENAI_EMBEDDING_BASE_URL": localURL, "OPENAI_EMBEDDING_MODEL": "embed", "OPENAI_EMBEDDING_API_KEY": "bad " + marker},
			wantName: "OPENAI_EMBEDDING_API_KEY",
		},
		{
			name:      "EMBEDDING_INPUT_PROFILE missing path",
			env:       map[string]string{"EMBEDDING_INPUT_PROFILE": filepath.Join(t.TempDir(), marker, "profile.json")},
			wantName:  "EMBEDDING_INPUT_PROFILE",
			forbidden: []string{"profile.json"},
		},
		{
			name:      "EMBEDDING_INPUT_PROFILE invalid JSON",
			env:       map[string]string{"EMBEDDING_INPUT_PROFILE": badEmbeddingJSON},
			wantName:  "EMBEDDING_INPUT_PROFILE",
			forbidden: []string{badEmbeddingJSON},
		},
		{
			name:      "ROUTING_PROFILE_FILE missing path",
			env:       map[string]string{"ROUTING_POLICY": "evidence", "ROUTING_PROFILE_FILE": filepath.Join(t.TempDir(), marker, "routing.json")},
			wantName:  "ROUTING_PROFILE_FILE",
			forbidden: []string{"routing.json"},
		},
		{
			name:      "ROUTING_PROFILE_FILE invalid provider content",
			env:       map[string]string{"ROUTING_POLICY": "evidence", "ROUTING_PROFILE_FILE": badRoutingJSON},
			wantName:  "ROUTING_PROFILE_FILE",
			forbidden: []string{badRoutingJSON, "unsupported provider"},
		},
		{
			name:     "ROUTING_MARGIN parser error",
			env:      map[string]string{"ROUTING_POLICY": "evidence", "ROUTING_MARGIN": marker},
			wantName: "ROUTING_MARGIN",
		},
		{
			name:      "AUTHZ_JWKS_FILE missing path",
			env:       map[string]string{"AUTHZ_JWKS_FILE": filepath.Join(t.TempDir(), marker, "jwks.json")},
			wantName:  "AUTHZ_JWKS_FILE",
			forbidden: []string{"jwks.json"},
		},
		{
			name:     "AUTHZ_ISSUER invalid address",
			env:      map[string]string{"AUTHZ_ISSUER": markerPlainURL},
			wantName: "AUTHZ_ISSUER",
		},
		{
			name:     "AUTHZ_ISSUER unparsable address",
			env:      map[string]string{"AUTHZ_ISSUER": unparsableURL},
			wantName: "AUTHZ_ISSUER",
		},
		{
			name:     "DOC_STORIES invalid story",
			env:      map[string]string{"DOC_STORIES": marker},
			wantName: "DOC_STORIES",
		},
		{
			name:     "DOCX_STORIES invalid story",
			env:      map[string]string{"DOCX_STORIES": marker},
			wantName: "DOCX_STORIES",
		},
		{
			name:     "CITATION_SUPPORT_MODEL unpinned",
			env:      map[string]string{"CITATION_SUPPORT_MODEL": marker},
			wantName: "CITATION_SUPPORT_MODEL",
		},
		{
			name:     "CITATION_SUPPORT_ENDPOINT invalid",
			env:      map[string]string{"CITATION_SUPPORT_MODEL": pinnedModel, "CITATION_SUPPORT_ENDPOINT": markerPlainURL},
			wantName: "CITATION_SUPPORT_ENDPOINT",
		},
		{
			name:     "CITATION_SUPPORT_ENDPOINT unparsable address",
			env:      map[string]string{"CITATION_SUPPORT_MODEL": pinnedModel, "CITATION_SUPPORT_ENDPOINT": unparsableURL},
			wantName: "CITATION_SUPPORT_ENDPOINT",
		},
		{
			name:     "CITATION_SUPPORT_TOKEN invalid",
			env:      map[string]string{"CITATION_SUPPORT_MODEL": pinnedModel, "CITATION_SUPPORT_TOKEN": "bad " + marker},
			wantName: "CITATION_SUPPORT_TOKEN",
		},
		{
			name:     "CITATION_SUPPORT_TIMEOUT parser error",
			env:      map[string]string{"CITATION_SUPPORT_MODEL": pinnedModel, "CITATION_SUPPORT_TIMEOUT": marker},
			wantName: "CITATION_SUPPORT_TIMEOUT",
		},
		{
			name:     "CITATION_SUPPORT_MAX_PAIRS parser error",
			env:      map[string]string{"CITATION_SUPPORT_MODEL": pinnedModel, "CITATION_SUPPORT_MAX_PAIRS": marker},
			wantName: "CITATION_SUPPORT_MAX_PAIRS",
		},
		{
			name:     "OTEL_EXPORTER_OTLP_PROTOCOL invalid",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "OTEL_TRACES_EXPORTER": "otlp", "OTEL_EXPORTER_OTLP_PROTOCOL": marker},
			wantName: "OTEL_EXPORTER_OTLP_PROTOCOL",
		},
		{
			name:     "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL invalid",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "OTEL_TRACES_EXPORTER": "otlp", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": marker},
			wantName: "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		},
		{
			name:     "OTEL_TRACES_SAMPLER invalid",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "OTEL_TRACES_EXPORTER": "otlp", "OTEL_TRACES_SAMPLER": marker},
			wantName: "OTEL_TRACES_SAMPLER",
		},
		{
			name:     "OTEL_TRACES_SAMPLER_ARG invalid",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "OTEL_TRACES_EXPORTER": "otlp", "OTEL_TRACES_SAMPLER": "traceidratio", "OTEL_TRACES_SAMPLER_ARG": marker},
			wantName: "OTEL_TRACES_SAMPLER_ARG",
		},
		{
			name:     "LANGSMITH_API_KEY whitespace",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "LANGSMITH_TRACING": "true", "LANGSMITH_API_KEY": "bad " + marker},
			wantName: "LANGSMITH_API_KEY",
		},
		{
			name:     "LANGSMITH_PROJECT control char",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "LANGSMITH_TRACING": "true", "LANGSMITH_API_KEY": "ls-key", "LANGSMITH_PROJECT": marker + "\n"},
			wantName: "LANGSMITH_PROJECT",
		},
		{
			name:     "LANGSMITH_ENDPOINT invalid",
			env:      map[string]string{"OTEL_SDK_DISABLED": "false", "LANGSMITH_TRACING": "true", "LANGSMITH_API_KEY": "ls-key", "LANGSMITH_ENDPOINT": markerQueryURL},
			wantName: "LANGSMITH_ENDPOINT",
		},
		{
			name:      "WORKER_QUEUE_SIZE out of range omits value",
			env:       map[string]string{"WORKER_QUEUE_SIZE": "999999"},
			wantName:  "WORKER_QUEUE_SIZE",
			forbidden: []string{"999999"},
		},
		{
			name:      "EMBED_CONCURRENCY out of range omits value",
			env:       map[string]string{"EMBED_CONCURRENCY": "999"},
			wantName:  "EMBED_CONCURRENCY",
			forbidden: []string{"999"},
		},
		{
			name:      "CHUNK_OVERLAP out of range omits computed bound",
			env:       map[string]string{"CHUNK_TOKEN_SIZE": "200", "CHUNK_OVERLAP": "150"},
			wantName:  "CHUNK_OVERLAP",
			forbidden: []string{"150", "100"},
		},
		{
			name:     "SERVER_HOST invalid",
			env:      map[string]string{"SERVER_HOST": marker + ":8081"},
			wantName: "SERVER_HOST",
		},
		{
			name:     "EVALUATION_COLLECTION_PREFIX set",
			env:      map[string]string{"EVALUATION_COLLECTION_PREFIX": marker},
			wantName: "EVALUATION_COLLECTION_PREFIX",
		},
	}

	for _, tc := range triggered {
		t.Run("triggered/"+tc.name, func(t *testing.T) {
			configureValidGrantsEnv(t, validJWKS)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			_, err := Load()
			require.Error(t, err)
			assertSafe(t, err, tc.forbidden...)
			safe, ok := SafeError(err)
			require.True(t, ok)
			require.Contains(t, safe, tc.wantName)
		})
	}
}
