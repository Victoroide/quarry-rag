package client_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocumentText(t *testing.T) {
	const (
		id          = "00000000-0000-4000-8000-000000000001"
		incarnation = "00000000-0000-4000-8000-00000000000a"
		text        = "Synthetic text\r\nπ"
	)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	for name, tc := range map[string]struct {
		tag, incarnation, body, failure string
	}{
		"plain tag":           {tag: `"` + digest + `"`, incarnation: incarnation, body: text},
		"weak tag of a proxy": {tag: `W/"` + digest + `"`, incarnation: incarnation, body: text},
		"tag with a suffix":   {tag: `"` + digest + `-gzip"`, incarnation: incarnation, body: text},
		"changed text":        {tag: `"` + digest + `"`, incarnation: incarnation, body: text + "x", failure: "does not match its digest"},
		"no tag":              {incarnation: incarnation, body: text, failure: "does not match its digest"},
		"no incarnation":      {tag: `"` + digest + `"`, body: text, failure: "names no document incarnation"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "GET /api/documents/"+id+"/text", r.Method+" "+r.URL.Path)
				assert.Equal(t, "synthetic-token", r.Header.Get("X-Service-Token"))
				w.Header().Set("ETag", tc.tag)
				w.Header().Set("X-Document-Incarnation", tc.incarnation)
				_, err := io.WriteString(w, tc.body)
				assert.NoError(t, err)
			})
			got, err := c.DocumentText(t.Context(), id)
			if tc.failure != "" {
				var unreadable *client.ResponseError
				require.ErrorAs(t, err, &unreadable)
				require.ErrorContains(t, err, tc.failure)
				require.NotContains(t, err.Error(), "Synthetic")
				return
			}
			require.NoError(t, err)
			require.Equal(t, &client.DocumentText{Text: text, SHA256: digest, Incarnation: incarnation}, got)
		})
	}
}

func TestDocumentTextRefusals(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusForbidden, http.StatusNotFound} {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
			_, err := io.WriteString(w, `{"error":"refused","message":"synthetic"}`)
			assert.NoError(t, err)
		})
		_, err := c.DocumentText(t.Context(), "00000000-0000-4000-8000-000000000001")
		var refusal *client.APIError
		require.True(t, errors.As(err, &refusal))
		require.Equal(t, status, refusal.StatusCode)
		require.Equal(t, "refused", refusal.Code)
	}
}
