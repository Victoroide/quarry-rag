package main

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

// unreachableDatabase refuses connections at once, so a start that reaches the
// database stops at the postgres stage.
const unreachableDatabase = "host=127.0.0.1 port=1 dbname=quarry connect_timeout=2"

func setOfflineStart(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range discoverConfigKeysFromPackage(t, "../../internal/config") {
		t.Setenv(key, "")
	}
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", unreachableDatabase)
	for key, value := range env {
		t.Setenv(key, value)
	}
}

func TestSettingsAreCheckedBeforeTheDatabase(t *testing.T) {
	provider := "http://127.0.0.1:1"
	for _, tc := range []struct {
		name    string
		env     map[string]string
		setting string
	}{
		{"metrics address without a port", map[string]string{"METRICS_ADDR": "notanaddress"}, "METRICS_ADDR"},
		{"metrics address of the API", map[string]string{"SERVER_HOST": "127.0.0.1", "SERVER_PORT": "18081", "METRICS_ADDR": "127.0.0.1:18081"}, "METRICS_ADDR"},
		{"MCP without a service token", map[string]string{"MCP_HTTP_ENABLED": "true"}, "MCP_HTTP_ENABLED"},
		{"MCP address without a host", map[string]string{"MCP_HTTP_ENABLED": "true", "SERVICE_TOKEN": "token", "MCP_HTTP_ADDR": ":8082"}, "MCP_HTTP_ADDR"},
		{"MCP for the pages of every site", map[string]string{"MCP_HTTP_ENABLED": "true", "SERVICE_TOKEN": "token", "MCP_HTTP_ALLOWED_ORIGINS": "*"}, "MCP_HTTP_ALLOWED_ORIGINS"},
		{"MCP discovery in service mode", map[string]string{"MCP_HTTP_ENABLED": "true", "SERVICE_TOKEN": "token", "MCP_HTTP_OAUTH_DISCOVERY": "true"}, "MCP_HTTP_OAUTH_DISCOVERY"},
		{"database address of spaces", map[string]string{"DATABASE_URL": "   "}, "DATABASE_URL"},
		{"duration without a unit", map[string]string{"QUERY_TIMEOUT": "abc"}, "QUERY_TIMEOUT"},
		{"dimensions above the PostgreSQL limit", map[string]string{"GO_RAG_FAKE_MODE": "false", "SERVICE_TOKEN": "token", "VECTOR_STORE": "postgres", "EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": provider, "OPENAI_EMBEDDING_MODEL": "embed", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat", "EMBEDDING_DIMENSIONS": "3000"}, "EMBEDDING_DIMENSIONS"},
		{"model that the synthesis profile does not know", map[string]string{"GO_RAG_FAKE_MODE": "false", "SERVICE_TOKEN": "token", "VECTOR_STORE": "postgres", "EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": provider, "OPENAI_EMBEDDING_MODEL": "embed", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat", "SYNTHESIS_INPUT_PROFILE": "strict"}, "SYNTHESIS_INPUT_PROFILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setOfflineStart(t, tc.env)
			stage, err := runServer(t.Context())
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.setting)
			redacted := fatalErrorForTelemetry(tracing.WithRedactIdentifiers(t.Context(), true), stage, err)
			require.Contains(t, redacted.Error(), tc.setting)
			require.NotEqual(t, fatalPostgres, stage, "the start reached the database: %v", err)
			require.NotEqual(t, fatalMigrations, stage)
			require.Contains(t, []fatalStage{fatalConfiguration, fatalSynthesisProfile}, stage, "%v", err)
		})
	}
}

// A path tells an operator which mount is wrong, so it stays in the message of
// service mode. Any other value stays out.
func TestRefusedStartShowsOnlyThePathOfAFile(t *testing.T) {
	const marker = "quarry-value-marker-1023"
	citation := map[string]string{"GO_RAG_FAKE_MODE": "false", "SERVICE_TOKEN": "token", "VECTOR_STORE": "postgres", "EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": "http://127.0.0.1:1", "OPENAI_EMBEDDING_MODEL": "embed", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat"}
	for setting, env := range map[string]map[string]string{
		"NO_EVIDENCE_CATALOG_FILE":          {"NO_EVIDENCE_CATALOG_FILE": marker},
		"CITATION_SUPPORT_CALIBRATION_FILE": {"CITATION_SUPPORT_CALIBRATION_FILE": marker, "CITATION_SUPPORT_MODEL": "model@sha256:" + strings.Repeat("a", 64)},
		"SYNTHESIS_INPUT_PROFILE":           {"SYNTHESIS_INPUT_PROFILE": "strict", "OPENAI_CHAT_MODEL": marker},
	} {
		t.Run(setting, func(t *testing.T) {
			merged := maps.Clone(citation)
			maps.Copy(merged, env)
			setOfflineStart(t, merged)
			_, err := runServer(t.Context())
			require.ErrorContains(t, err, setting)
			require.Equal(t, strings.HasSuffix(setting, "_FILE"), strings.Contains(err.Error(), marker), "%v", err)
		})
	}
}

func TestPostgresVectorLimitIsTheOneOfTheStore(t *testing.T) {
	env := map[string]string{"GO_RAG_FAKE_MODE": "false", "SERVICE_TOKEN": "token", "VECTOR_STORE": "postgres", "EMBEDDING_PROVIDER": "openai", "OPENAI_BASE_URL": "http://127.0.0.1:1", "OPENAI_EMBEDDING_MODEL": "embed", "LLM_PROVIDER": "openai", "OPENAI_CHAT_MODEL": "chat"}
	for _, dimensions := range []int{1, 1024, 1999, 2000, 2001, 3000, 4096} {
		setOfflineStart(t, env)
		t.Setenv("EMBEDDING_DIMENSIONS", fmt.Sprint(dimensions))
		_, loadErr := config.Load()
		_, storeErr := pgstore.ValidateVectorDimensions(dimensions)
		require.Equal(t, storeErr == nil, loadErr == nil, "dimensions %d: store %v, configuration %v", dimensions, storeErr, loadErr)
		if loadErr != nil {
			require.ErrorContains(t, loadErr, "EMBEDDING_DIMENSIONS")
		}
	}
}
