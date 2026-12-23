package mcphttp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"
)

// FuzzReadMessage checks that only one complete request or notification passes,
// unchanged, and that every other body gets a refusal.
func FuzzReadMessage(f *testing.F) {
	for _, body := range []string{
		listCall, listTools, "[" + listCall + "]", "\n[]", "", "null", listCall + listCall, `{"jsonrpc":"2.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":1.5,"method":"subscriptions/listen"}`, `{"jsonrpc":"2.0","id":1,"method":"ping","method":"subscriptions/listen"}`,
		`{"jsonrpc":"2.0","id":1,"Method":"initialize","method":"tools/call"}`, "\xef\xbb\xbf" + listTools, `{"jsonrpc":"2.0","id":"` + "\xe9" + `","method":"ping"}`, `{"jsonrpc":"2.0","id":{},"method":"ping"}`,
	} {
		f.Add([]byte(body), version)
		f.Add([]byte(body), "")
	}
	f.Fuzz(func(t *testing.T, body []byte, protocol string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("MCP-Protocol-Version", protocol)
		w := httptest.NewRecorder()
		read, ok := readMessage(w, r, r.Body)
		if !ok {
			require.Nil(t, read)
			require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, w.Code)
			require.Equal(t, "application/json", w.Header().Get("Content-Type"))
			require.True(t, json.Valid(w.Body.Bytes()), "%s", w.Body)
			return
		}
		require.Zero(t, w.Body.Len())
		require.Equal(t, body, read)
		require.True(t, utf8.Valid(read))
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &object))
		message, err := jsonrpc.DecodeMessage(body)
		require.NoError(t, err)
		request, isRequest := message.(*jsonrpc.Request)
		require.True(t, isRequest)
		require.NotEqual(t, "subscriptions/listen", request.Method)
		if protocol == "" {
			require.Equal(t, "initialize", request.Method)
		}
	})
}
