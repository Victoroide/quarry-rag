package pinecone

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	sdk "github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

func TestOnlyPineconesNotFoundMeansThatTheIndexIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		delay  time.Duration
		gone   bool
	}{
		"not found":     {status: 404, body: `{"error":{"code":"NOT_FOUND","message":"Index quarry not found."},"status":404}`, gone: true},
		"proxy 404":     {status: 404, body: `<html>404 page not found</html>`},
		"empty 404":     {status: 404},
		"refused key":   {status: 401, body: `{"error":{"code":"UNAUTHENTICATED","message":"Invalid API key."},"status":401}`},
		"forbidden":     {status: 403, body: `{"error":{"code":"FORBIDDEN","message":"No access."},"status":403}`},
		"rate limit":    {status: 429, body: `{"error":{"code":"RESOURCE_EXHAUSTED","message":"Too many requests."},"status":429}`},
		"server error":  {status: 500, body: `{"error":{"code":"INTERNAL","message":"Index quarry not found."},"status":500}`},
		"late response": {status: 404, body: `{"error":{"code":"NOT_FOUND","message":"Index quarry not found."},"status":404}`, delay: 400 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(tc.delay)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			pc, err := sdk.NewClient(sdk.NewClientParams{ApiKey: "fixture", Host: server.URL, RestClient: server.Client()})
			require.NoError(t, err)
			timeout := 5 * time.Second
			if tc.delay > 0 {
				timeout = 100 * time.Millisecond
			}
			_, err = newPineconeClient(t.Context(), &config.Config{PineconeIndexName: "quarry", PineconeTimeout: timeout, EmbeddingDimensions: 4}, pc)
			require.Error(t, err)
			require.Equal(t, tc.gone, IndexNotFound(err), "%v", err)
		})
	}
	require.False(t, IndexNotFound(nil))
	require.False(t, IndexNotFound(errors.New("not found")))
	require.False(t, IndexNotFound(&sdk.PineconeError{Code: 404}))
}

func TestHostProject(t *testing.T) {
	for _, tc := range []struct{ index, host, project string }{
		{"quarry", "quarry-4zo0ijk.svc.aped-4627-b74a.pinecone.io", "4zo0ijk"},
		{"quarry-g2", "https://quarry-g2-4zo0ijk.svc.us-east1-aws.pinecone.io", "4zo0ijk"},
		{"quarry", "quarry-g2-4zo0ijk.svc.us-east1-aws.pinecone.io", ""},
		{"quarry", "other-4zo0ijk.svc.us-east1-aws.pinecone.io", ""},
		{"quarry", "quarry-.svc.pinecone.io", ""},
		{"quarry", "", ""},
		{"", "-4zo0ijk.svc.pinecone.io", ""},
	} {
		require.Equal(t, tc.project, HostProject(tc.index, tc.host), tc)
	}
}
