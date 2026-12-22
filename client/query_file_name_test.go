package client_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryFileNames(t *testing.T) {
	const chunks = `"scored_chunks":[{"doc_id":"a","file_name":"annual \"report\".pdf"},{"doc_id":"b"}]`
	want := []client.ScoredChunkResponse{{DocID: "a", FileName: `annual "report".pdf`}, {DocID: "b"}}
	for _, requested := range []bool{false, true} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]json.RawMessage
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if requested {
				assert.JSONEq(t, `true`, string(body["include_file_name"]))
			} else {
				assert.NotContains(t, body, "include_file_name", "an older server rejects the field")
			}
			if r.Header.Get("Accept") == "text/event-stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, err := io.WriteString(w, "event: context\ndata: {"+chunks+"}\n\nevent: done\ndata: {}\n\n")
				assert.NoError(t, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, err := io.WriteString(w, "{"+chunks+"}")
			assert.NoError(t, err)
		})
		req := client.QueryRequest{Query: "archive", IncludeFileName: requested}
		got, err := c.Query(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, want, got.ScoredChunks)

		var streamed client.QueryStreamContext
		require.NoError(t, c.QueryStream(t.Context(), req, func(event client.Event) error {
			if event.Type == "context" {
				return json.Unmarshal(event.Data, &streamed)
			}
			return nil
		}))
		require.Equal(t, want, streamed.ScoredChunks)
	}
}
