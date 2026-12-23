package mcptools

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLostConnectionSaysWhetherTheTextMayBeAccepted(t *testing.T) {
	t.Run("reset during the answer", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusAccepted,
				Header:        http.Header{"Content-Type": {"application/json"}},
				ContentLength: 90,
				Body:          resetBody{strings.NewReader(`{"document_id":`)},
			}, nil
		})
		api, err := client.New("http://service.invalid", client.WithHTTPClient(&http.Client{Transport: transport}))
		require.NoError(t, err)
		response, err := api.Ingest(t.Context(), client.IngestRequest{Content: "synthetic text"})
		_, err = IngestionResult(response, err, "", repeatText)
		require.Error(t, err)
		assert.Contains(t, toolErrorMessage(err, ""), "accepted")
	})
	t.Run("proxy is down", func(t *testing.T) {
		s := httptest.NewServer(http.NotFoundHandler())
		s.Close()
		proxy, err := url.Parse(s.URL)
		require.NoError(t, err)
		api, err := client.New("http://service.invalid", client.WithHTTPClient(&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}))
		require.NoError(t, err)
		response, err := api.Ingest(t.Context(), client.IngestRequest{Content: "synthetic text"})
		_, err = IngestionResult(response, err, "", repeatText)
		require.ErrorContains(t, err, "proxyconnect")
		assert.NotContains(t, toolErrorMessage(err, ""), "accepted")
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// resetBody returns its data and then a connection reset, as a read of the
// answer does after the status line has arrived.
type resetBody struct{ rest io.Reader }

func (b resetBody) Read(p []byte) (int, error) {
	n, err := b.rest.Read(p)
	if errors.Is(err, io.EOF) {
		err = &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	}
	return n, err
}

func (resetBody) Close() error { return nil }
