package ocr

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTikaVersionReturnsTheLineOfTheServer(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		status  int
		want    string
		wantErr string
	}{
		"a version":            {body: "Apache Tika 4.0.0\n", status: 200, want: "Apache Tika 4.0.0"},
		"no body":              {status: 200},
		"an answer of a page":  {body: "<html><body>proxy</body></html>", status: 200},
		"a long line":          {body: strings.Repeat("a", 200), status: 200},
		"with control signs":   {body: "Tika\x1b[31m 4", status: 200},
		"a server that failed": {status: 503, wantErr: "ocr: the text recognition server answered with status 503"},
	} {
		t.Run(name, func(t *testing.T) {
			var asked []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.Method+" "+r.URL.Path)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			version, err := NewTika(server.URL, time.Minute, 1, nil).Version(t.Context())
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, version)
			require.Equal(t, []string{"GET /version"}, asked, "the question changes nothing")
		})
	}
}

func TestTikaVersionErrorHoldsNoAddress(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	address := server.URL
	server.Close()
	_, err := NewTika(address, time.Minute, 1, nil).Version(t.Context())
	require.Error(t, err)
	require.NotContains(t, err.Error(), strings.TrimPrefix(address, "http://"))
}
