package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const valueMarker = "quarry-value-marker-1023"

// offlineEnvironment is a valid offline configuration that each case changes.
func offlineEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range discoverConfigEnvKeys(t) {
		t.Setenv(key, "")
	}
	for _, key := range []string{"PGHOST", "PGHOSTADDR", "PGSERVICE"} {
		t.Setenv(key, "")
	}
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
}

func loadWith(t *testing.T, env map[string]string) (*Config, error) {
	t.Helper()
	offlineEnvironment(t)
	for key, value := range env {
		t.Setenv(key, value)
	}
	return Load()
}

// startChecks runs the checks that the server runs before its first connection.
func startChecks(t *testing.T, env map[string]string) (*Config, error) {
	t.Helper()
	cfg, err := loadWith(t, env)
	if err != nil {
		return nil, err
	}
	if err = cfg.ValidateMetricsAddr(t.Context()); err == nil {
		err = cfg.LoadMCPHTTP(t.Context())
	}
	return cfg, err
}

func requireStops(t *testing.T, env map[string]string, setting, accepts string) {
	t.Helper()
	_, err := startChecks(t, env)
	require.Error(t, err)
	safe, ok := SafeError(err)
	require.True(t, ok, "error without a safe message: %v", err)
	for _, text := range []string{err.Error(), safe} {
		require.Contains(t, text, setting)
		require.Contains(t, text, accepts)
		require.NotContains(t, text, valueMarker)
	}
}

func TestMalformedValueNamesWhatTheSettingAccepts(t *testing.T) {
	for _, tc := range []struct{ setting, accepts string }{
		{"GO_RAG_FAKE_MODE", "true or false"},
		{"EMBEDDING_MODEL_CHECK", "true or false"},
		{"EXTRACT_ISOLATION", "true or false"},
		{"OTEL_SDK_DISABLED", "true or false"},
		{"WORKER_QUEUE_SIZE", "a whole number"},
		{"AWS_MAX_ATTEMPTS", "a whole number"},
		{"MAX_UPLOAD_BYTES", "a whole number"},
		{"QUERY_TIMEOUT", "a duration such as 30s"},
		{"OCR_TIMEOUT", "a duration such as 30s"},
		{"MIN_RELEVANCE_SCORE", "a number"},
		{"DOC_STORIES", "footnotes"},
		{"DOCX_STORIES", "footnotes"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			requireStops(t, map[string]string{tc.setting: valueMarker}, tc.setting, tc.accepts)
		})
	}
}

func TestRequiredSettingIsNotSatisfiedByWhitespace(t *testing.T) {
	for _, value := range []string{" ", "   ", "\t", " \n "} {
		_, err := loadWith(t, map[string]string{"DATABASE_URL": value})
		require.ErrorContains(t, err, "DATABASE_URL", "value %q", value)
	}
}

func TestWhitespaceDatabaseURLKeepsWorkingWhenThePostgresEnvironmentNamesTheServer(t *testing.T) {
	for _, key := range []string{"PGHOST", "PGHOSTADDR", "PGSERVICE"} {
		t.Run(key, func(t *testing.T) {
			offlineEnvironment(t)
			t.Setenv("DATABASE_URL", "  ")
			t.Setenv(key, "db.internal")
			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, "  ", cfg.DatabaseURL)
		})
	}
	t.Run("blank PGHOST names nothing", func(t *testing.T) {
		_, err := loadWith(t, map[string]string{"DATABASE_URL": "  ", "PGHOST": "  "})
		require.ErrorContains(t, err, "DATABASE_URL")
	})
}

func TestOutOfRangeNumberIsNotRepeated(t *testing.T) {
	for _, setting := range []string{"WORKER_QUEUE_SIZE", "EMBED_CONCURRENCY"} {
		_, err := loadWith(t, map[string]string{setting: "987654321"})
		require.ErrorContains(t, err, setting+" must be between 1 and")
		require.NotContains(t, err.Error(), "987654321")
	}
}

func TestMissingFileIsReportedWithItsPath(t *testing.T) {
	_, err := loadWith(t, map[string]string{"ROUTING_POLICY": "evidence", "ROUTING_PROFILE_FILE": t.TempDir() + "/" + valueMarker})
	require.ErrorContains(t, err, "ROUTING_PROFILE_FILE")
	require.ErrorContains(t, err, valueMarker)
}

var (
	bedrockStart = map[string]string{"GO_RAG_FAKE_MODE": "false", "VECTOR_STORE": "postgres", "AWS_REGION": "us-east-1", "SERVICE_TOKEN": "token"}
	openAIStart  = map[string]string{
		"GO_RAG_FAKE_MODE": "false", "VECTOR_STORE": "postgres", "SERVICE_TOKEN": "token", "OPENAI_BASE_URL": "http://127.0.0.1:1",
		"LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat", "EMBEDDING_PROVIDER": "openai", "OPENAI_EMBEDDING_MODEL": "embed",
	}
)

func TestMalformedNameOfACalledModelStopsTheStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		setting string
	}{
		{"blank openai chat model", merge(openAIStart, "OPENAI_CHAT_MODEL", "  "), "OPENAI_CHAT_MODEL"},
		{"blank openai embedding model", merge(openAIStart, "OPENAI_EMBEDDING_MODEL", "  "), "OPENAI_EMBEDDING_MODEL"},
		{"embedding model of spaces", merge(bedrockStart, "BEDROCK_EMBED_MODEL", " "), "BEDROCK_EMBED_MODEL"},
		{"embedding model with a line break from a file", merge(bedrockStart, "BEDROCK_EMBED_MODEL", "amazon.titan-embed-text-v2:0\n"), "BEDROCK_EMBED_MODEL"},
		{"fallback model by default", merge(bedrockStart, "BEDROCK_FALLBACK_MODEL", "\t"), "BEDROCK_FALLBACK_MODEL"},
		{"fallback model with hybrid routing", merge(bedrockStart, "SYNTHESIS_MODEL", "hybrid", "BEDROCK_FALLBACK_MODEL", "a b"), "BEDROCK_FALLBACK_MODEL"},
		{"primary model with primary routing", merge(bedrockStart, "SYNTHESIS_MODEL", "primary", "BEDROCK_PRIMARY_MODEL", "   "), "BEDROCK_PRIMARY_MODEL"},
		{"primary model with hybrid routing", merge(bedrockStart, "SYNTHESIS_MODEL", "hybrid", "BEDROCK_PRIMARY_MODEL", "a b"), "BEDROCK_PRIMARY_MODEL"},
	} {
		t.Run(tc.name, func(t *testing.T) { requireStops(t, tc.env, tc.setting, "must name a model") })
	}
}

func TestOpenAICompatibleModelNameMayContainSpaces(t *testing.T) {
	for _, setting := range []string{"OPENAI_CHAT_MODEL", "OPENAI_EMBEDDING_MODEL"} {
		for _, env := range []map[string]string{openAIStart, bedrockStart, {}} {
			cfg, err := loadWith(t, merge(env, setting, "my local model"))
			require.NoError(t, err)
			require.Empty(t, cfg.Warnings)
		}
	}
}

func TestBlankRegionStopsOnlyWhereARequestCallsAWS(t *testing.T) {
	requireStops(t, merge(bedrockStart, "AWS_REGION", " "), "AWS_REGION", "missing")
	evidence := merge(openAIStart, "LLM_PROVIDER", "bedrock", "QUERY_ANSWER_POLICY", "evidence_only", "AWS_REGION", " ")
	_, err := loadWith(t, evidence)
	require.NoError(t, err)
	requireStops(t, merge(evidence, "S3_BUCKET", "files"), "AWS_REGION", "missing")
	requireStops(t, merge(evidence, "AWS_REGION", ""), "AWS_REGION", "missing")
}

func TestSettingsOfAFeatureThatIsOffWarnInsteadOfStopping(t *testing.T) {
	bedrockWithOpenAIChat := map[string]string{
		"GO_RAG_FAKE_MODE": "false", "VECTOR_STORE": "postgres", "SERVICE_TOKEN": "token",
		"LLM_PROVIDER": "openai", "OPENAI_BASE_URL": "http://127.0.0.1:1", "OPENAI_CHAT_MODEL": "chat",
		"AWS_REGION": "us-east-1",
	}
	for _, tc := range []struct {
		name    string
		env     map[string]string
		setting string
		reason  string
	}{
		{"bedrock model under openai", merge(bedrockWithOpenAIChat, "BEDROCK_PRIMARY_MODEL", "   "), "BEDROCK_PRIMARY_MODEL", "LLM_PROVIDER"},
		{"blank openai model in offline mode", map[string]string{"OPENAI_CHAT_MODEL": "  "}, "OPENAI_CHAT_MODEL", "offline"},
		{"blank openai model under bedrock", merge(bedrockStart, "OPENAI_EMBEDDING_MODEL", "  "), "OPENAI_EMBEDDING_MODEL", "EMBEDDING_PROVIDER"},
		{"primary model that fallback routing never calls", merge(bedrockStart, "BEDROCK_PRIMARY_MODEL", "   "), "BEDROCK_PRIMARY_MODEL", "SYNTHESIS_MODEL is fallback"},
		{"fallback model that primary routing calls only for a long context", merge(bedrockStart, "SYNTHESIS_MODEL", "primary", "BEDROCK_FALLBACK_MODEL", " "), "BEDROCK_FALLBACK_MODEL", "SYNTHESIS_MODEL is primary"},
		{"synthesis model without generated answers", merge(bedrockStart, "QUERY_ANSWER_POLICY", "evidence_only", "BEDROCK_FALLBACK_MODEL", " "), "BEDROCK_FALLBACK_MODEL", "evidence_only"},
		{"citation timeout without a model", merge(bedrockWithOpenAIChat, "CITATION_SUPPORT_TIMEOUT", valueMarker), "CITATION_SUPPORT_TIMEOUT", "CITATION_SUPPORT_MODEL"},
		{"citation timeout in offline mode", map[string]string{"CITATION_SUPPORT_TIMEOUT": valueMarker, "CITATION_SUPPORT_MODEL": "model@sha256:" + strings.Repeat("a", 64)}, "CITATION_SUPPORT_TIMEOUT", "offline"},
		{"bedrock model in offline mode", map[string]string{"BEDROCK_FALLBACK_MODEL": "  "}, "BEDROCK_FALLBACK_MODEL", "offline"},
		{"synthesis routing under openai", merge(bedrockWithOpenAIChat, "SYNTHESIS_MODEL", "primary"), "SYNTHESIS_MODEL", "LLM_PROVIDER"},
		{"dimensions above the postgres limit in offline mode", map[string]string{"VECTOR_STORE": "postgres", "EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": "http://127.0.0.1:1", "OPENAI_EMBEDDING_MODEL": "embed", "EMBEDDING_DIMENSIONS": "3000"}, "EMBEDDING_DIMENSIONS", "above the PostgreSQL limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadWith(t, tc.env)
			require.NoError(t, err)
			var matching []string
			for _, warning := range cfg.Warnings {
				if strings.Contains(warning, tc.setting) {
					matching = append(matching, warning)
				}
			}
			require.Len(t, matching, 1, "warnings: %v", cfg.Warnings)
			require.Contains(t, matching[0], tc.reason)
			require.NotContains(t, matching[0], valueMarker)
		})
	}
}

func merge(base map[string]string, pairs ...string) map[string]string {
	merged := map[string]string{}
	for key, value := range base {
		merged[key] = value
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		merged[pairs[i]] = pairs[i+1]
	}
	return merged
}

func TestSettingsInUseAreNotWarnedAbout(t *testing.T) {
	cfg, err := loadWith(t, map[string]string{"METRICS_ADDR": "127.0.0.1:9090", "SERVER_PORT": "8081"})
	require.NoError(t, err)
	require.Empty(t, cfg.Warnings)
}

func TestDefaultCitationSettingsAreNotWarnedAbout(t *testing.T) {
	for _, env := range []map[string]string{{}, openAIStart} {
		cfg, err := loadWith(t, merge(env, "CITATION_SUPPORT_TIMEOUT", "2s", "CITATION_SUPPORT_MAX_PAIRS", "8"))
		require.NoError(t, err)
		require.Empty(t, cfg.Warnings)
	}
}

func TestMetricsAddressIsChecked(t *testing.T) {
	for _, value := range []string{"notanaddress", "9090", ":99999", ":-1", ":9090\n", ":no-such-service", "127.0.0.1:-1", "a b:9090", "http://127.0.0.1:9090", "[::1:9090"} {
		t.Run(value, func(t *testing.T) {
			requireStops(t, map[string]string{"METRICS_ADDR": value}, "METRICS_ADDR", "host and port")
		})
	}
	for _, value := range []string{":9090", "127.0.0.1:9090", "[::1]:9090", "localhost:9090", "0.0.0.0:0", ":0", "[fe80::1%eth0]:9090", "localhost:http", ":", "127.0.0.1:", ":+9090", ":09090"} {
		t.Run("accepts "+value, func(t *testing.T) {
			cfg, err := startChecks(t, map[string]string{"METRICS_ADDR": value})
			require.NoError(t, err)
			require.Equal(t, value, cfg.MetricsAddr)
		})
	}
}

func TestMetricsAddressMustNotTakeTheAddressOfTheAPI(t *testing.T) {
	for _, tc := range []struct {
		name         string
		host, port   string
		metrics      string
		wantConflict bool
	}{
		{"same port, same host", "127.0.0.1", "8081", "127.0.0.1:8081", true},
		{"same port, both on every interface", "", "8081", ":8081", true},
		{"same port, wildcard spelled differently", "", "8081", "0.0.0.0:8081", true},
		{"same port, wildcard against the unspecified IPv6 address", "::", "8081", "0.0.0.0:8081", true},
		{"default port of the API", "", "", ":8081", true},
		{"same host, other port", "127.0.0.1", "8081", "127.0.0.1:8082", false},
		{"other host, same port", "127.0.0.1", "8081", "[::1]:8081", false},
		{"ephemeral port", "", "8081", ":0", false},
		{"port by the name of its service", "127.0.0.1", "80", "127.0.0.1:http", true},
		{"host names are compared without their case", "Example.Test", "8081", "example.test:8081", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"SERVER_HOST": tc.host, "SERVER_PORT": tc.port, "METRICS_ADDR": tc.metrics}
			if !tc.wantConflict {
				cfg, err := startChecks(t, env)
				require.NoError(t, err)
				require.Equal(t, tc.metrics, cfg.MetricsAddr)
				return
			}
			requireStops(t, env, "METRICS_ADDR", "SERVER_PORT")
		})
	}
}

func TestPostgresVectorLimitHasOneDefinition(t *testing.T) {
	env := map[string]string{"GO_RAG_FAKE_MODE": "false", "VECTOR_STORE": "postgres", "SERVICE_TOKEN": "token", "EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": "http://127.0.0.1:1", "OPENAI_EMBEDDING_MODEL": "embed", "AWS_REGION": "us-east-1", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat"}
	accepted := func(dimensions int) error {
		_, err := loadWith(t, merge(env, "EMBEDDING_DIMENSIONS", fmt.Sprint(dimensions)))
		return err
	}
	require.NoError(t, accepted(1))
	// The refused dimensions start above one limit: search for it.
	low, high := 1, 4096
	require.Error(t, accepted(high), "no dimension was refused up to 4096")
	for high-low > 1 {
		middle := (low + high) / 2
		if accepted(middle) == nil {
			low = middle
		} else {
			high = middle
		}
	}
	limit := low
	err := accepted(limit + 1)
	require.ErrorContains(t, err, "EMBEDDING_DIMENSIONS")
	require.ErrorContains(t, err, fmt.Sprint(limit))
	require.ErrorContains(t, accepted(4096), "EMBEDDING_DIMENSIONS")
	_, err = loadWith(t, merge(env, "EMBEDDING_DIMENSIONS", "3000", "VECTOR_STORE", "pinecone", "PINECONE_API_KEY", "key", "PINECONE_INDEX_NAME", "index"))
	require.NoError(t, err, "the limit of the PostgreSQL store does not apply to another store")
}
