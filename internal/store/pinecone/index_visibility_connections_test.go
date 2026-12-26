package pinecone

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil/conncount"
	pc "github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVisibilityPlaneReusesConnectionsAtItsConcurrency(t *testing.T) {
	conncount.Exactly(t, func(t *testing.T) {
		const callers, requests = 8, 600
		server := conncount.NewTLS(conncount.Together(callers, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		})))
		defer server.Close()
		idx := &pc.Index{Host: server.Listener.Addr().String(), Spec: &pc.IndexSpec{Serverless: &pc.ServerlessSpec{}}}
		plane, err := newVisibilityPlane(idx, "test-key", callers)
		require.NoError(t, err)
		// Trust the test certificate and keep what the transport was built with.
		transport := plane.http.Transport.(*http.Transport)
		transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		transport.ForceAttemptHTTP2 = false

		var next atomic.Int64
		var group sync.WaitGroup
		for range callers {
			group.Add(1)
			go func() {
				defer group.Done()
				for next.Add(1) <= requests {
					var reply struct{}
					if _, err := plane.post(t.Context(), "/query", []byte(`{}`), &reply); !assert.NoError(t, err) {
						return
					}
				}
			}()
		}
		group.Wait()
		assert.Equal(t, callers, server.Opened())
	})
}
