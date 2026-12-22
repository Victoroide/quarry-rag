package config

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/stretchr/testify/require"
)

// localAddress returns a local base address that no test calls.
func localAddress(port string) string {
	address := url.URL{Scheme: "http", Host: "localhost:" + port, Path: "/v1"}
	return address.String()
}

var (
	chatAddress      = localAddress("11434")
	embeddingAddress = localAddress("11435")
)

func embeddingEndpointEnvironment(t *testing.T) {
	t.Helper()
	providerEnvironment(t)
	t.Setenv("OPENAI_BASE_URL", chatAddress)
	t.Setenv("OPENAI_API_KEY", "chat-key")
	t.Setenv("OPENAI_EMBEDDING_BASE_URL", "")
	t.Setenv("OPENAI_EMBEDDING_API_KEY", "")
}

func TestEmbeddingEndpointIsTheMainEndpointByDefault(t *testing.T) {
	embeddingEndpointEnvironment(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.Empty(t, cfg.OpenAIEmbeddingBaseURL)
	require.Empty(t, cfg.OpenAIEmbeddingAPIKey)
	require.Equal(t, chatAddress, cfg.EmbeddingBaseURL())
	require.Equal(t, "chat-key", cfg.EmbeddingAPIKey())
}

func TestEmbeddingEndpointOverridesAddressAndKey(t *testing.T) {
	embeddingEndpointEnvironment(t)
	t.Setenv("OPENAI_EMBEDDING_BASE_URL", embeddingAddress)
	t.Setenv("OPENAI_EMBEDDING_API_KEY", "embedding-key")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, embeddingAddress, cfg.EmbeddingBaseURL())
	require.Equal(t, "embedding-key", cfg.EmbeddingAPIKey())
	require.Equal(t, chatAddress, cfg.OpenAIBaseURL)
	require.Equal(t, "chat-key", cfg.OpenAIAPIKey)
}

func TestEmbeddingEndpointNeverInheritsTheMainKey(t *testing.T) {
	embeddingEndpointEnvironment(t)
	t.Setenv("OPENAI_EMBEDDING_BASE_URL", embeddingAddress)
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, embeddingAddress, cfg.EmbeddingBaseURL())
	require.Empty(t, cfg.EmbeddingAPIKey(), "the key of the answer endpoint must not reach another address")
	require.Equal(t, "chat-key", cfg.OpenAIAPIKey)
}

func TestEmbeddingEndpointValidation(t *testing.T) {
	const (
		address = "config: OPENAI_EMBEDDING_BASE_URL must be an absolute HTTP address without credentials, query or fragment"
		key     = "config: OPENAI_EMBEDDING_API_KEY must not contain whitespace or control characters"
	)
	for _, tc := range []struct{ name, address, key, mainKey, provider, want string }{
		{name: "relative", address: "private/v1", want: address},
		{name: "no scheme", address: "private:8080", want: address},
		{name: "file", address: "file:/private", want: address},
		{name: "credentials", address: "http://user:private@" + strings.TrimPrefix(embeddingAddress, "http://"), want: address},
		{name: "query", address: embeddingAddress + "?token=private", want: address},
		{name: "empty query", address: embeddingAddress + "?", want: address},
		{name: "fragment", address: embeddingAddress + "#private", want: address},
		{name: "whitespace", address: embeddingAddress + " private", want: address},
		{name: "key with newline", address: embeddingAddress, key: "private\nkey", want: key},
		{name: "key with space", address: embeddingAddress, key: "private key", want: key},
		{name: "main key with newline", address: embeddingAddress, mainKey: "private\nkey", want: "config: OPENAI_API_KEY must not contain whitespace or control characters"},
		{name: "key without address", key: "private", want: "config: OPENAI_EMBEDDING_API_KEY requires OPENAI_EMBEDDING_BASE_URL"},
		{name: "address for bedrock", address: embeddingAddress, provider: "bedrock", want: "config: OPENAI_EMBEDDING_BASE_URL requires EMBEDDING_PROVIDER=openai"},
		{name: "key for bedrock", key: "private", provider: "bedrock", want: "config: OPENAI_EMBEDDING_API_KEY requires OPENAI_EMBEDDING_BASE_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			embeddingEndpointEnvironment(t)
			if tc.provider != "" {
				t.Setenv("EMBEDDING_PROVIDER", tc.provider)
			}
			t.Setenv("OPENAI_EMBEDDING_BASE_URL", tc.address)
			t.Setenv("OPENAI_EMBEDDING_API_KEY", tc.key)
			if tc.mainKey != "" {
				t.Setenv("OPENAI_API_KEY", tc.mainKey)
			}
			_, err := Load()
			require.EqualError(t, err, tc.want)
			require.NotContains(t, err.Error(), "private")
			require.NotContains(t, err.Error(), "chat-key")
		})
	}
}

func TestMainAddressIsOptionalOnlyWhenNothingUsesIt(t *testing.T) {
	embeddingEndpointEnvironment(t)
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_EMBEDDING_BASE_URL", embeddingAddress)
	_, err := Load()
	require.ErrorContains(t, err, "OPENAI_BASE_URL", "answers still need the main address")

	t.Setenv("LLM_PROVIDER", "bedrock")
	t.Setenv("AWS_REGION", "us-east-1")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, embeddingAddress, cfg.EmbeddingBaseURL())

	t.Setenv("OPENAI_EMBEDDING_BASE_URL", "")
	_, err = Load()
	require.ErrorContains(t, err, "OPENAI_BASE_URL", "embeddings without their own address need the main one")
}

func TestRoutingProfileBindsTheEmbeddingAddress(t *testing.T) {
	routingConfigEnvironment(t)
	t.Setenv("ROUTING_POLICY", "evidence")
	t.Setenv("EMBEDDING_PROVIDER", "openai")
	t.Setenv("OPENAI_EMBEDDING_MODEL", "local-embed")
	t.Setenv("OPENAI_BASE_URL", chatAddress)
	t.Setenv("ROUTING_EMBEDDING_REVISION", "release-1")
	profile := func(address string) string {
		digest := sha256.Sum256([]byte(address))
		return fmt.Sprintf(`{"schema_version":1,"profiles":[{"provider":"openai","model":"local-embed","dimensions":1024,"metric":"cosine","margin":0.09,"version":"v1","endpoint_sha256":%q,"model_revision":"release-1"}]}`, hex.EncodeToString(digest[:]))
	}

	t.Setenv("ROUTING_PROFILE_FILE", writeRoutingProfileFile(t, profile(chatAddress)))
	cfg, err := Load()
	require.NoError(t, err)
	require.True(t, cfg.RoutingCalibrationMatched, "without an embedding address the main address is the identity")

	t.Setenv("OPENAI_EMBEDDING_BASE_URL", embeddingAddress+"/")
	cfg, err = Load()
	require.NoError(t, err)
	require.False(t, cfg.RoutingCalibrationMatched, "a calibration of the main address does not describe another address")
	digest := sha256.Sum256([]byte(embeddingAddress))
	require.Equal(t, hex.EncodeToString(digest[:]), cfg.ActiveEmbeddingProfile().EndpointSHA256)

	t.Setenv("ROUTING_PROFILE_FILE", writeRoutingProfileFile(t, profile(embeddingAddress)))
	cfg, err = Load()
	require.NoError(t, err)
	require.True(t, cfg.RoutingCalibrationMatched, "a calibration of the embedding address matches it")
}

func TestExactInputProfileFollowsTheEmbeddingAddress(t *testing.T) {
	dir := t.TempDir()
	in, err := os.Open("../embeddinginput/testdata/cl100k_base.tiktoken.gz")
	require.NoError(t, err)
	defer func() { require.NoError(t, in.Close()) }()
	z, err := gzip.NewReader(in)
	require.NoError(t, err)
	ranks, err := io.ReadAll(io.LimitReader(z, 2<<20+1))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ranks.tiktoken"), ranks, 0o600))
	const model = "text-embedding-3-small"
	path := filepath.Join(dir, "profile.json")
	definition := fmt.Sprintf(`{"provider":"openai","model":%q,"revision":%q,"max_tokens":8,"tokenizer":{"type":"tiktoken","version":"cl100k_base","sha256":"223921b76ee99bde995b7ff738513eef100fb51d18c93597a113bcffe865b2a7","artifact":"ranks.tiktoken"}}`, model, model)
	require.NoError(t, os.WriteFile(path, []byte(definition), 0o600))

	embeddingEndpointEnvironment(t)
	t.Setenv("OPENAI_EMBEDDING_MODEL", model)
	t.Setenv("EMBEDDING_INPUT_PROFILE", path)
	t.Setenv("OPENAI_BASE_URL", embeddinginput.OpenAIEndpoint)
	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg.EmbeddingInputProfile, "the public address is verified")

	t.Setenv("OPENAI_EMBEDDING_BASE_URL", embeddingAddress)
	_, err = Load()
	require.ErrorContains(t, err, "EMBEDDING_INPUT_PROFILE")
	require.True(t, strings.Contains(err.Error(), "unverified for this endpoint"), "the address that is called decides, not the main one")

	t.Setenv("OPENAI_BASE_URL", chatAddress)
	t.Setenv("OPENAI_EMBEDDING_BASE_URL", embeddinginput.OpenAIEndpoint)
	cfg, err = Load()
	require.NoError(t, err)
	require.NotNil(t, cfg.EmbeddingInputProfile)
}
