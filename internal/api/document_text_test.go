package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const textIncarnation = "20000000-0000-4000-8000-000000000005"

type textDocuments struct {
	domain.ChunkStore
	content string
}

func (s textDocuments) ReadDocumentText(context.Context, domain.DocumentID) (domain.DocumentText, bool, error) {
	return domain.DocumentText{Content: s.content, Incarnation: textIncarnation}, true, nil
}

// TestDocumentTextStaysOutOfTheLogs reads the largest stored text through the whole
// router, with GET and HEAD, and with the setting off.
func TestDocumentTextStaysOutOfTheLogs(t *testing.T) {
	const phrase = "synthetic confidential phrase "
	content := strings.Repeat(phrase, domain.MaxContentBytes/len(phrase)) + "end"
	var output bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	var servers []*httptest.Server
	serve := func(enabled bool) (string, *client.Client) {
		srv := httptest.NewServer(NewRouter(&RouterDeps{ChunkStore: textDocuments{content: content},
			Config: &config.Config{ServiceToken: "permitted", DocumentTextDownload: enabled}}))
		t.Cleanup(srv.Close)
		servers = append(servers, srv)
		c, err := client.New(srv.URL, client.WithServiceToken("permitted"))
		require.NoError(t, err)
		return srv.URL, c
	}
	url, reader := serve(true)
	text, err := reader.DocumentText(t.Context(), grantsQuarantineID)
	require.NoError(t, err)
	require.True(t, text.Text == content, "the text arrives unchanged")
	require.Equal(t, textIncarnation, text.Incarnation)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, url+"/documents/"+grantsQuarantineID+"/text", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("X-Service-Token", "permitted")
	head, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = body.ReadFrom(head.Body)
	require.NoError(t, err)
	require.NoError(t, head.Body.Close())
	require.Equal(t, http.StatusOK, head.StatusCode)
	require.Zero(t, body.Len())
	require.EqualValues(t, len(content), head.ContentLength)
	require.Equal(t, `"`+text.SHA256+`"`, head.Header.Get("ETag"))

	_, reader = serve(false)
	_, err = reader.DocumentText(t.Context(), grantsQuarantineID)
	var refusal *client.APIError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, http.StatusForbidden, refusal.StatusCode)

	for _, srv := range servers {
		srv.Close() // Waits for the lines of the last requests.
	}
	require.Contains(t, output.String(), "/documents/"+grantsQuarantineID+"/text")
	require.NotContains(t, output.String(), "confidential")
}
