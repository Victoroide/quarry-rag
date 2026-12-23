package mcphttp

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const filterCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_query","arguments":{"query":"q","filter_metadata":[` +
	`{"key":"year","op":"gte","value":2024},{"key":"id","op":"in","value":[9007199254740993,"a"]}]}}}`

func TestQueryFiltersReachTheServiceOverHTTP(t *testing.T) {
	var body string
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		sent, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		body = string(sent)
		assert.Equal(t, "/query", r.URL.Path)
		_, _ = io.WriteString(w, `{"answer":"none","finish_reason":"no_evidence","filter_matched":false,"scored_chunks":[]}`)
	}, serviceGate)

	got := post(t, server, filterCall)
	text, failed := toolText(t, got)
	require.False(t, failed, text)
	require.JSONEq(t, `{"query":"q","filter_metadata":[{"key":"year","op":"gte","value":2024},{"key":"id","op":"in","value":[9007199254740993,"a"]}]}`, body)
	require.Contains(t, body, "9007199254740993", "the digits of a number reach the service")
	require.Contains(t, text, `"filter_matched":false`)
}

func TestQueryFiltersAreCheckedBeforeTheService(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	for _, conditions := range []string{`null`, `[]`, `[{"key":"k","op":"like","value":1}]`, `[{"key":"k","op":"eq","value":null}]`} {
		got := post(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_query","arguments":{"query":"q","filter_metadata":`+conditions+`}}}`)
		text, failed := toolText(t, got)
		require.True(t, failed, conditions)
		require.True(t, strings.Contains(text, "filter_metadata"), text)
	}
}
