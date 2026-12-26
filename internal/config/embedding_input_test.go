package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestEmbeddingInputProfileStartup(t *testing.T) {
	providerEnvironment(t)
	t.Setenv("EXTRACTION_CHUNK_VERSION", "release")
	t.Setenv("EMBEDDING_INPUT_PROFILE", "")
	cfg, err := Load()
	require.NoError(t, err)
	require.Nil(t, cfg.EmbeddingInputProfile)
	withoutInputLimits := cfg.TextProfile()

	path := filepath.Join(t.TempDir(), "embedding.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"embed","revision":"r1","max_characters":6}`), 0o600))
	t.Setenv("EMBEDDING_INPUT_PROFILE", path)
	cfg, err = Load()
	require.NoError(t, err)
	require.NotNil(t, cfg.EmbeddingInputProfile)
	withInputLimits := cfg.TextProfile()
	require.Contains(t, withInputLimits, withoutInputLimits+"/input=")

	require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"other","revision":"r2","max_characters":6}`), 0o600))
	t.Setenv("OPENAI_EMBEDDING_MODEL", "other")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, withInputLimits, cfg.TextProfile(), "changing the model alone preserves the chunk settings")
	require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"other","revision":"r2","max_characters":7}`), 0o600))
	cfg, err = Load()
	require.NoError(t, err)
	require.NotEqual(t, withInputLimits, cfg.TextProfile(), "changing input limits changes chunk identity")

	t.Setenv("OPENAI_EMBEDDING_MODEL", "embed")
	_, err = Load()
	require.ErrorContains(t, err, "EMBEDDING_INPUT_PROFILE")
}

func TestEmbeddingContext(t *testing.T) {
	providerEnvironment(t)
	t.Setenv("VECTOR_STORE", "postgres")
	for _, value := range []string{"", "none"} {
		t.Setenv("EMBEDDING_CONTEXT", value)
		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, EmbeddingContextNone, cfg.EmbeddingContext)
	}
	load := func(context, words string) error {
		t.Setenv("EMBEDDING_CONTEXT", context)
		t.Setenv("KEYWORD_SEARCH", words)
		_, err := Load()
		return err
	}
	require.EqualError(t, load("title", "on"), "config: EMBEDDING_CONTEXT must be none or name")
	require.ErrorContains(t, load("name", "off"), "EMBEDDING_CONTEXT=name requires KEYWORD_SEARCH=on")
	require.NoError(t, load("name", "on"))
	path := filepath.Join(t.TempDir(), "embedding.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"embed","revision":"r1","max_bytes":1023}`), 0o600))
	t.Setenv("EMBEDDING_INPUT_PROFILE", path)
	require.ErrorContains(t, load("name", "on"), "256 tokens, 1024 bytes and 1024 characters or more")
	require.NoError(t, load("none", "on"))
	require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"embed","revision":"r1","max_bytes":1024}`), 0o600))
	require.NoError(t, load("name", "on"))
}

func TestNamesNeedRoomInTheInputProfile(t *testing.T) {
	limited := func(limit string) *embeddinginput.Profile {
		path := filepath.Join(t.TempDir(), "embedding.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"embed","revision":"r1",`+limit+`}`), 0o600))
		profile, err := embeddinginput.Load(path, embeddinginput.Target{Provider: "openai", Model: "embed"})
		require.NoError(t, err)
		return profile
	}
	exact := func(tokens int) *embeddinginput.Profile {
		return testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", tokens)
	}
	for _, tc := range []struct {
		name    string
		profile *embeddinginput.Profile
		fits    bool
	}{
		{"no profile", nil, true},
		{"1023 bytes", limited(`"max_bytes":1023`), false},
		{"1024 bytes", limited(`"max_bytes":1024`), true},
		{"1023 characters", limited(`"max_characters":1023`), false},
		{"1024 characters", limited(`"max_characters":1024`), true},
		{"255 tokens", exact(255), false},
		{"256 tokens", exact(256), true},
	} {
		cfg := Config{EmbeddingContext: EmbeddingContextName, KeywordSearch: true, EmbeddingInputProfile: tc.profile}
		err := cfg.checkEmbeddingContext()
		require.Equal(t, tc.fits, err == nil, "%s: %v", tc.name, err)
		cfg.EmbeddingContext = EmbeddingContextNone
		require.NoError(t, cfg.checkEmbeddingContext(), tc.name)
	}
}
