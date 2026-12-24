package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDocumentTextDownloadIsOffByDefault(t *testing.T) {
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		t.Setenv("DOCUMENT_TEXT_DOWNLOAD", value)
		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, want, cfg.DocumentTextDownload, "%q", value)
	}
	t.Setenv("DOCUMENT_TEXT_DOWNLOAD", "sometimes")
	_, err := Load()
	require.ErrorContains(t, err, "DOCUMENT_TEXT_DOWNLOAD")
}
