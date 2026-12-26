package client_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/testutil/conncount"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reuseDocID = "00000000-0000-4000-8000-000000000001"

func documentHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/documents/"+reuseDocID {
			t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(client.DocumentSummary{ID: reuseDocID, DocType: "guide", Status: "completed"}))
	}
}

// getDocuments sends requests for one document from callers goroutines at once.
func getDocuments(t *testing.T, c *client.Client, callers, requests int) {
	t.Helper()
	var next atomic.Int64
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			for next.Add(1) <= int64(requests) {
				if _, err := c.GetDocument(t.Context(), reuseDocID); !assert.NoError(t, err) {
					return
				}
			}
		}()
	}
	group.Wait()
}

func TestCallersAtOnceReuseConnections(t *testing.T) {
	conncount.Exactly(t, func(t *testing.T) {
		for _, callers := range []int{1, 4, 32} {
			server := conncount.New(conncount.Together(callers, documentHandler(t)))
			c, err := client.New(server.URL)
			require.NoError(t, err)
			getDocuments(t, c, callers, 1000)
			assert.Equal(t, callers, server.Opened(), "callers=%d", callers)
			server.Close()
		}
	})
}

type countingTransport struct {
	next  http.RoundTripper
	calls atomic.Int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.next.RoundTrip(r)
}

func TestSuppliedHTTPClientKeepsItsTransport(t *testing.T) {
	server := conncount.New(documentHandler(t))
	defer server.Close()
	transport := &countingTransport{next: http.DefaultTransport.(*http.Transport).Clone()}
	c, err := client.New(server.URL, client.WithHTTPClient(&http.Client{Transport: transport}))
	require.NoError(t, err)
	getDocuments(t, c, 4, 100)
	assert.EqualValues(t, 100, transport.calls.Load())
}

func TestCloseIdleConnectionsLeavesNoneOpen(t *testing.T) {
	server := conncount.New(documentHandler(t))
	defer server.Close()
	c, err := client.New(server.URL)
	require.NoError(t, err)
	getDocuments(t, c, 8, 100)
	require.Positive(t, server.Open())
	c.CloseIdleConnections()
	assert.Eventually(t, func() bool { return server.Open() == 0 }, 10*time.Second, time.Millisecond)
}

func TestClientFollowsAReplacedDefaultTransport(t *testing.T) {
	server := conncount.New(documentHandler(t))
	defer server.Close()
	c, err := client.New(server.URL)
	require.NoError(t, err)
	getDocuments(t, c, 1, 1)

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	replacement := &countingTransport{next: original}
	http.DefaultTransport = replacement
	getDocuments(t, c, 1, 1)
	assert.EqualValues(t, 1, replacement.calls.Load())

	other := original.(*http.Transport).Clone()
	var proxied atomic.Int64
	other.Proxy = func(*http.Request) (*url.URL, error) { proxied.Add(1); return nil, nil }
	http.DefaultTransport = other
	getDocuments(t, c, 1, 1)
	assert.Positive(t, proxied.Load())
}
