package mcphttp

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	changeID          = "10000000-0000-4000-8000-000000000004"
	changeIncarnation = "20000000-0000-4000-8000-000000000005"
)

func updateCall(arguments string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_update_document","arguments":` + arguments + `}}`
}

// patched records the requests of the tool and answers each with its status and body.
type patched struct {
	mu                     sync.Mutex
	methods, paths, bodies []string
	incarnations           [][]string
	status                 int
	answer                 string
	retryAfter             string
}

func (p *patched) handle(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.methods, p.paths, p.bodies = append(p.methods, r.Method), append(p.paths, r.URL.Path), append(p.bodies, string(body))
		p.incarnations = append(p.incarnations, r.Header.Values("X-Document-Incarnation"))
		w.Header().Set("Content-Type", "application/json")
		if p.retryAfter != "" {
			w.Header().Set("Retry-After", p.retryAfter)
		}
		w.WriteHeader(p.status)
		_, _ = io.WriteString(w, p.answer)
	}
}

func (p *patched) requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.bodies)
}

func TestUpdateReachesTheServiceOverHTTP(t *testing.T) {
	p := &patched{status: http.StatusOK, answer: `{"document_id":"` + changeID + `","incarnation":"` + changeIncarnation + `","metadata":{"doc_type":"contract","id":9007199254740993}}`}
	server := serve(t, p.handle(t), serviceGate, func(o *Options) { o.CallTimeout = 30 * time.Second })

	text, failed := toolText(t, post(t, server, updateCall(`{"document_id":"`+changeID+`","set_metadata":{"id":9007199254740993,"year":2024.0,"wide":1234567890123456789012345678.10},"remove_metadata":["draft"],"incarnation":"`+changeIncarnation+`"}`)))
	require.False(t, failed, text)
	require.Equal(t, []string{http.MethodPatch}, p.methods)
	require.Equal(t, []string{"/documents/" + changeID}, p.paths)
	require.Equal(t, []string{`{"set_metadata":{"id":9007199254740993,"wide":1234567890123456789012345678.10,"year":2024},"remove_metadata":["draft"]}`}, p.bodies)
	require.Equal(t, [][]string{{changeIncarnation}}, p.incarnations)
	require.Contains(t, text, `"id":9007199254740993`, "the answer has every digit")
	require.Contains(t, text, `"incarnation":"`+changeIncarnation+`"`)
}

func TestUpdateWithoutAnIncarnationHasNoPrecondition(t *testing.T) {
	p := &patched{status: http.StatusOK, answer: `{"document_id":"` + changeID + `","incarnation":"` + changeIncarnation + `","metadata":{}}`}
	server := serve(t, p.handle(t), serviceGate, func(o *Options) { o.CallTimeout = 30 * time.Second })
	text, failed := toolText(t, post(t, server, updateCall(`{"document_id":"`+changeID+`","remove_metadata":["a"]}`)))
	require.False(t, failed, text)
	require.Equal(t, [][]string{nil}, p.incarnations)
	require.Equal(t, []string{`{"remove_metadata":["a"]}`}, p.bodies)
}

func TestUpdateIsCheckedBeforeTheService(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	prefix := `{"document_id":"` + changeID + `",`
	for name, arguments := range map[string]string{
		"null incarnation":    prefix + `"remove_metadata":["a"],"incarnation":null}`,
		"empty incarnation":   prefix + `"remove_metadata":["a"],"incarnation":""}`,
		"bad incarnation":     prefix + `"remove_metadata":["a"],"incarnation":"2d43ca1476bc4f72bf85e7a607a1197d"}`,
		"no names":            prefix + `"remove_metadata":[]}`,
		"101 names":           prefix + `"remove_metadata":["n"` + strings.Repeat(`,"n"`, 100) + `]}`,
		"null names":          prefix + `"remove_metadata":null}`,
		"null fields":         prefix + `"set_metadata":null}`,
		"fields as a list":    prefix + `"set_metadata":[1]}`,
		"unknown argument":    prefix + `"metadata":{"a":1}}`,
		"missing document ID": `{"remove_metadata":["a"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			text, failed := toolText(t, post(t, server, updateCall(arguments)))
			require.True(t, failed)
			require.Contains(t, text, "validating")
		})
	}
}

func TestUpdateShowsWhatAnOlderServiceAnswers(t *testing.T) {
	p := &patched{status: http.StatusMethodNotAllowed, answer: "Method Not Allowed\n"}
	server := serve(t, p.handle(t), serviceGate, func(o *Options) { o.CallTimeout = 30 * time.Second })
	text, failed := toolText(t, post(t, server, updateCall(`{"document_id":"`+changeID+`","remove_metadata":["a"]}`)))
	require.True(t, failed)
	require.True(t, strings.HasPrefix(text, "405 http_error: Method Not Allowed"), text)
	require.Equal(t, 1, p.requests(), "one request, never repeated")
}

func TestUpdateShowsWhenToTryAgain(t *testing.T) {
	p := &patched{status: http.StatusServiceUnavailable, retryAfter: "5", answer: `{"error":"busy","message":"document is in use by another operation; retry the same request"}`}
	server := serve(t, p.handle(t), serviceGate, func(o *Options) { o.CallTimeout = 30 * time.Second })
	text, failed := toolText(t, post(t, server, updateCall(`{"document_id":"`+changeID+`","set_metadata":{"a":1}}`)))
	require.True(t, failed)
	require.Contains(t, text, "503 busy: document is in use by another operation")
	require.Contains(t, text, "retry after 5s")
	require.Equal(t, 1, p.requests())
}
