package llm

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil/conncount"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func answerJSON() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

// postAtOnce sends requests from callers goroutines at once.
func postAtOnce(t *testing.T, c *OpenAIHTTPClient, callers, requests int) {
	t.Helper()
	var next atomic.Int64
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			var result struct{ OK bool }
			for next.Add(1) <= int64(requests) {
				if !assert.NoError(t, c.Decode(t.Context(), "/embeddings", map[string]string{"input": "text"}, &result)) {
					return
				}
			}
		}()
	}
	group.Wait()
}

func TestOpenAIHTTPClientReusesConnectionsAtItsConcurrency(t *testing.T) {
	conncount.Exactly(t, func(t *testing.T) {
		for _, concurrency := range []int{10, 32} {
			server := conncount.New(conncount.Together(concurrency, answerJSON()))
			c, err := NewOpenAIHTTPClient(server.URL, "", concurrency)
			require.NoError(t, err)
			postAtOnce(t, c, concurrency, 500)
			assert.Equal(t, concurrency, server.Opened())
			server.Close()
		}
	})
}
