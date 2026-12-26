package citationsupport

import (
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/testutil/conncount"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runVerifier(t *testing.T, v *Verifier, callers, requests int) {
	t.Helper()
	var next atomic.Int64
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			for next.Add(1) <= int64(requests) {
				statuses, err := v.Verify(t.Context(), Batch{Pairs: []Pair{{Claim: "事実", Body: "Fact"}}, Claims: [][]int{{0}}})
				if !assert.NoError(t, err) || !assert.Equal(t, []Status{Supported}, statuses) {
					return
				}
			}
		}()
	}
	group.Wait()
}

func TestVerifierReusesConnectionsAtItsConcurrency(t *testing.T) {
	conncount.Exactly(t, func(t *testing.T) {
		const callers, requests = 16, 2000
		c := testCalibration()
		server := conncount.New(conncount.Together(callers, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(verifierResponse{Model: testModel, Results: []Prediction{
				{ClaimLanguage: "ja", EvidenceLanguages: []string{"en"}, Scores: &Scores{Supported: .98, Contradicted: .01, Insufficient: .01}},
			}})
		})))
		defer server.Close()
		v, err := newVerifier(testModel, server.URL, "", &c, callers, nil)
		require.NoError(t, err)

		runVerifier(t, v, callers, requests)
		assert.Equal(t, callers, server.Opened())
	})
}

// Claims and evidence go to the endpoint directly, whatever the environment says.
func TestVerifierTransportUsesNoProxy(t *testing.T) {
	c := testCalibration()
	for concurrency, idle := range map[int]int{1: 4, 32: 32} {
		v, err := newVerifier(testModel, "http://127.0.0.1:1", "", &c, concurrency, nil)
		require.NoError(t, err)
		transport := v.client.Transport.(*http.Transport)
		assert.Nil(t, transport.Proxy)
		assert.Equal(t, idle, transport.MaxIdleConnsPerHost)
		assert.Equal(t, 30*time.Second, transport.IdleConnTimeout)
		assert.True(t, transport.ForceAttemptHTTP2)
	}
}
