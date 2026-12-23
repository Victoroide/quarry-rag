package mcphttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/mcptools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	serviceToken = "service-token-of-the-caller"
	version      = "2025-11-25"
	emptyPage    = `{"documents":[],"next_after":null}`
	listCall     = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_list_documents","arguments":{}}}`
	listTools    = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
)

// subjectToken has the form that the client accepts.
var subjectToken = func() string {
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"RS256"}`)) + "." + encode([]byte(`{"sub":"a"}`)) + "." + encode([]byte("signature"))
}()

func serviceGate(next http.HandlerFunc) http.HandlerFunc {
	return middleware.RequireServiceTokens([]string{serviceToken, "second-caller"}, next)
}

// subjectGate does with an admitted request what the gate of grants mode does:
// it removes the credentials and ends the context when they expire.
func subjectGate(expiry func() time.Time) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			expires := expiry()
			ctx, cancel := context.WithDeadline(r.Context(), expires)
			defer cancel()
			admitted := r.Clone(middleware.ContextWithSubject(ctx, middleware.VerifiedSubject{ExpiresAt: expires}))
			admitted.Header.Del("Authorization")
			admitted.Header.Del("X-Service-Token")
			next(w, admitted)
		}
	}
}

func answerEmptyPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, emptyPage)
}

// serve gives a body so much time to arrive that a busy machine does not refuse it.
func serve(t *testing.T, api http.HandlerFunc, gate func(http.HandlerFunc) http.HandlerFunc, change ...func(*Options)) *httptest.Server {
	t.Helper()
	return serveWithReadTimeout(t, time.Minute, api, gate, change...)
}

func serveWithReadTimeout(t *testing.T, limit time.Duration, api http.HandlerFunc, gate func(http.HandlerFunc) http.HandlerFunc, change ...func(*Options)) *httptest.Server {
	t.Helper()
	opts := Options{Concurrency: 4, CallTimeout: 5 * time.Second}
	for _, c := range change {
		c(&opts)
	}
	h, err := New(api, gate, opts)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(middleware.RequestID(h))
	server.Config.ReadTimeout = limit
	server.Start()
	t.Cleanup(server.Close)
	return server
}

type reply struct {
	status int
	header http.Header
	body   string
}

func newPost(ctx context.Context, t *testing.T, server *httptest.Server, body string, headers ...string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(body))
	require.NoError(t, err)
	for name, value := range map[string]string{
		"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		"Mcp-Protocol-Version": version, "X-Service-Token": serviceToken,
	} {
		r.Header.Set(name, value)
	}
	for i := 0; i < len(headers); i += 2 {
		if headers[i+1] == "" {
			r.Header.Del(headers[i])
			continue
		}
		r.Header.Set(headers[i], headers[i+1])
	}
	return r
}

func send(t *testing.T, server *httptest.Server, r *http.Request) reply {
	t.Helper()
	resp, err := server.Client().Do(r)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return reply{resp.StatusCode, resp.Header, string(body)}
}

func post(t *testing.T, server *httptest.Server, body string, headers ...string) reply {
	t.Helper()
	return send(t, server, newPost(t.Context(), t, server, body, headers...))
}

// toolText returns the text of a tool result and whether it is an error.
func toolText(t *testing.T, r reply) (text string, failed bool) {
	t.Helper()
	require.Equal(t, http.StatusOK, r.status, r.body)
	var message struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	require.NoError(t, json.Unmarshal([]byte(r.body), &message))
	require.Len(t, message.Result.Content, 1, r.body)
	return message.Result.Content[0].Text, message.Result.IsError
}

func noAPI(t *testing.T) http.HandlerFunc {
	return func(http.ResponseWriter, *http.Request) { t.Error("the API was called") }
}

func TestNewRefusesUnusableLimits(t *testing.T) {
	for _, opts := range []Options{{CallTimeout: time.Second}, {Concurrency: 1}, {Concurrency: -1, CallTimeout: time.Second}} {
		_, err := New(noAPI(t), serviceGate, opts)
		require.Error(t, err)
	}
}

func TestOrigin(t *testing.T) {
	const allowed = "https://app.example"
	server := serve(t, answerEmptyPage, serviceGate, func(o *Options) { o.AllowedOrigins = []string{allowed} })
	self := "http://" + server.Listener.Addr().String()
	for _, tc := range []struct {
		name    string
		origins []string
		status  int
	}{
		{"absent", nil, http.StatusOK},
		{"allowed", []string{allowed}, http.StatusOK},
		{"other", []string{"https://evil.example"}, http.StatusForbidden},
		{"equal to Host", []string{self}, http.StatusForbidden},
		{"null", []string{"null"}, http.StatusForbidden},
		{"empty", []string{""}, http.StatusForbidden},
		{"other scheme", []string{"http://app.example"}, http.StatusForbidden},
		{"other port", []string{allowed + ":8443"}, http.StatusForbidden},
		{"subdomain", []string{"https://app.example.evil.example"}, http.StatusForbidden},
		{"list in one header", []string{allowed + ", " + allowed}, http.StatusForbidden},
		{"repeated", []string{allowed, allowed}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPost(t.Context(), t, server, listCall)
			r.Header["Origin"] = tc.origins
			got := send(t, server, r)
			require.Equal(t, tc.status, got.status, got.body)
			if tc.status == http.StatusForbidden {
				require.JSONEq(t, `{"error":"forbidden","message":"origin not allowed"}`, got.body)
			}
			require.Empty(t, got.header.Get("Access-Control-Allow-Origin"))
		})
	}
	t.Run("before the credentials", func(t *testing.T) {
		got := post(t, server, listCall, "Origin", "https://evil.example", "X-Service-Token", "wrong")
		require.Equal(t, http.StatusForbidden, got.status)
	})
}

func TestForeignHostOnALoopbackAddress(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	r := newPost(t.Context(), t, server, listCall)
	r.Host = "rebound.example"
	require.Equal(t, http.StatusForbidden, send(t, server, r).status)
}

func TestEveryMethodNeedsACredential(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	bodies := []string{listCall}
	for _, method := range []string{"initialize", "tools/list", "server/discover", "ping", "notifications/initialized", "subscriptions/listen"} {
		bodies = append(bodies, `{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`)
	}
	for _, body := range bodies {
		for _, token := range []string{"", "wrong", serviceToken + ","} {
			got := post(t, server, body, "X-Service-Token", token)
			require.Equal(t, http.StatusUnauthorized, got.status, body)
			require.JSONEq(t, `{"error":"unauthorized","message":"invalid or missing X-Service-Token"}`, got.body)
		}
	}
}

func TestBodyThatIsTooLarge(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	got := post(t, server, `{"padding":"`+strings.Repeat("a", maxBodyBytes)+`"}`)
	require.Equal(t, http.StatusRequestEntityTooLarge, got.status)
	require.JSONEq(t, `{"error":"validation","message":"request body exceeds maximum size"}`, got.body)

	t.Run("without a length", func(t *testing.T) {
		r := newPost(t.Context(), t, server, "")
		r.Body, r.ContentLength = io.NopCloser(io.LimitReader(endless{}, maxBodyBytes+1)), -1
		require.Equal(t, http.StatusRequestEntityTooLarge, send(t, server, r).status)
	})
}

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestBodyUpToTheLimitReachesTheAPI(t *testing.T) {
	var length atomic.Int64
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		length.Store(r.ContentLength)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"document_id":"a","status":"processing"}`)
	}, serviceGate)
	const head = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_ingest_text","arguments":{"content":"`
	const tail = `"}}}`
	got := post(t, server, head+strings.Repeat("a", maxBodyBytes-len(head)-len(tail))+tail)
	_, failed := toolText(t, got)
	require.False(t, failed)
	require.Greater(t, length.Load(), int64(8_097_152), "the API's own limit is reached first")
}

// rawPost sends the headers and a part of the body over a connection that the
// test controls.
func rawPost(t *testing.T, server *httptest.Server, declared int, part string) net.Conn {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nX-Service-Token: %s\r\nContent-Type: application/json\r\n"+
		"Accept: application/json, text/event-stream\r\nMCP-Protocol-Version: %s\r\nContent-Length: %d\r\n\r\n%s",
		server.Listener.Addr(), serviceToken, version, declared, part)
	require.NoError(t, err)
	return conn
}

func TestBodyThatIsTooSlow(t *testing.T) {
	server := serveWithReadTimeout(t, 500*time.Millisecond, noAPI(t), serviceGate, func(o *Options) { o.Concurrency = 1 })
	conn := rawPost(t, server, 100, `{"jsonrpc"`)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(answer), "408 Request Timeout")
	require.Contains(t, string(answer), `{"error":"timeout","message":"request body not received in time"}`)
	require.NotContains(t, string(answer), "127.0.0.1")
	require.Equal(t, http.StatusOK, post(t, server, listTools).status, "the slot is free again")
}

// Callers whose bodies do not arrive must not keep others from their answers.
func TestSlowSendersTakeNoSlot(t *testing.T) {
	server := serve(t, answerEmptyPage, serviceGate, func(o *Options) { o.Concurrency = 1 })
	for range 4 {
		rawPost(t, server, 100, `{"jsonrpc"`)
	}
	require.Equal(t, http.StatusOK, post(t, server, listCall).status)
}

func TestLargeBodiesAreHandledOneAtATime(t *testing.T) {
	started, finish := make(chan struct{}, 4*largeBodySlots), make(chan struct{})
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > largeBodyBytes {
			started <- struct{}{}
			<-finish
		}
		answerEmptyPage(w, r)
	}, serviceGate, func(o *Options) { o.Concurrency = 16 })
	large := strings.Replace(listCall, `"quarry_list_documents","arguments":{}`, `"quarry_ingest_text","arguments":{"content":"`+strings.Repeat("a", largeBodyBytes)+`"}`, 1)
	var held sync.WaitGroup
	for range largeBodySlots {
		held.Go(func() { assert.Equal(t, http.StatusOK, post(t, server, large).status) })
		<-started
	}
	got := post(t, server, large)
	require.Equal(t, http.StatusServiceUnavailable, got.status)
	require.Equal(t, "1", got.header.Get("Retry-After"))
	require.JSONEq(t, `{"error":"overloaded","message":"too many concurrent large MCP requests"}`, got.body)
	require.Equal(t, http.StatusOK, post(t, server, listCall).status, "other requests go on")
	close(finish)
	held.Wait()
	for range 2 * largeBodySlots {
		require.Equal(t, http.StatusOK, post(t, server, large).status)
	}
	for range 2 * largeBodySlots {
		require.Equal(t, http.StatusRequestEntityTooLarge, post(t, server, strings.Repeat(" ", maxBodyBytes+1)).status)
	}
}

func TestMessageWithTooManyValues(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	const head = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_ingest_text","arguments":{"content":"a","metadata":{"a":[`
	for name, values := range map[string]string{
		"numbers": strings.Repeat("1,", maxValues) + "1", "objects": strings.Repeat("{},", maxValues) + "1", "lists": strings.Repeat("[],", maxValues) + "1",
	} {
		t.Run(name, func(t *testing.T) {
			got := post(t, server, head+values+"]}}}}")
			require.Equal(t, http.StatusRequestEntityTooLarge, got.status)
			require.JSONEq(t, `{"error":"validation","message":"request body holds too many values"}`, got.body)
		})
	}
	count, depth := valuesIn([]byte(`{"a,[{":"\\\",[{\\","b":[1,{"c":2}],"d":[]}`))
	require.Equal(t, []int{7, 3}, []int{count, depth})
}

func TestMessageThatIsNestedTooDeeply(t *testing.T) {
	server := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"document_id":"a","status":"processing"}`)
	}, serviceGate)
	nested := func(levels int) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_ingest_text","arguments":{"content":"a","metadata":{"a":` +
			strings.Repeat("[", levels) + strings.Repeat("]", levels) + `}}}}`
	}
	// The message has four levels of its own.
	_, failed := toolText(t, post(t, server, nested(maxDepth-4)))
	require.False(t, failed)
	got := post(t, server, nested(maxDepth-3))
	require.Equal(t, http.StatusBadRequest, got.status)
	require.JSONEq(t, `{"error":"validation","message":"request body is nested too deeply"}`, got.body)
}

func TestReadMessageHidesWhyABodyWasNotRead(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", brokenBody{})
	w := httptest.NewRecorder()
	_, ok := readMessage(w, r, r.Body)
	require.False(t, ok)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.JSONEq(t, `{"error":"validation","message":"request body could not be read"}`, w.Body.String())
}

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) {
	return 0, &net.OpError{Op: "read", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 8082}, Err: io.ErrUnexpectedEOF}
}

func TestMessagesThatAreRefused(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"%s","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`
	withMeta := func(method, v string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + fmt.Sprintf(meta, v) + `}}`
	}
	for _, tc := range []struct {
		name, body string
		headers    []string
		status     int
		want       string
	}{
		{"batch", "[" + listCall + "]", nil, http.StatusBadRequest, "batches are not supported"},
		{"batch after spaces", " \r\n\t[" + listCall + "," + listCall + "]", nil, http.StatusBadRequest, "batches are not supported"},
		{"batch of the version that had them", "[" + listCall + "]", []string{"Mcp-Protocol-Version", "2025-03-26"}, http.StatusBadRequest, "batches are not supported"},
		{"batch without a version", "[" + listCall + "]", []string{"Mcp-Protocol-Version", ""}, http.StatusBadRequest, "batches are not supported"},
		{"empty", "", nil, http.StatusBadRequest, "must be one JSON-RPC request"},
		{"null", "null", nil, http.StatusBadRequest, "must be one JSON-RPC request"},
		{"two messages", listCall + listCall, nil, http.StatusBadRequest, "must be one JSON-RPC request"},
		{"text that is not UTF-8", strings.Replace(listCall, `{}`, `{"after":"caf`+"\xe9"+`"}`, 1), nil, http.StatusBadRequest, "must be valid UTF-8"},
		{"response", `{"jsonrpc":"2.0","id":1,"result":{}}`, nil, http.StatusBadRequest, "must be one JSON-RPC request"},
		{"call without an ID", strings.Replace(listCall, `"id":1,`, "", 1), nil, http.StatusBadRequest, "missing id"},
		{"call with a null ID", strings.Replace(listCall, `"id":1`, `"id":null`, 1), nil, http.StatusBadRequest, "missing id"},
		{"no version", listCall, []string{"Mcp-Protocol-Version", ""}, http.StatusBadRequest, "MCP-Protocol-Version header is required"},
		{"old version", listCall, []string{"Mcp-Protocol-Version", "2025-03-26"}, http.StatusBadRequest, "supported versions: 2026-07-28,2025-11-25,2025-06-18"},
		{"future version", withMeta("tools/list", "2099-01-01"), []string{"Mcp-Protocol-Version", "2099-01-01", "Mcp-Method", "tools/list"}, http.StatusBadRequest, `"supported":["2026-07-28","2025-11-25","2025-06-18"]`},
		{"version that is no date", listCall, []string{"Mcp-Protocol-Version", "newest"}, http.StatusBadRequest, "protocolVersion"},
		{"two versions", withMeta("tools/list", "2026-07-28"), nil, http.StatusBadRequest, "does not match"},
		{"subscription", withMeta("subscriptions/listen", "2026-07-28"), []string{"Mcp-Protocol-Version", "2026-07-28", "Mcp-Method", "subscriptions/listen"}, http.StatusNotFound, "-32601"},
		{"subscription of an old version", `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{}}`, nil, http.StatusNotFound, "-32601"},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"files/read"}`, nil, http.StatusBadRequest, "unsupported"},
		{"other content type", listCall, []string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType, "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := post(t, server, tc.body, tc.headers...)
			require.Equal(t, tc.status, got.status, got.body)
			require.Contains(t, got.body, tc.want)
		})
	}
	t.Run("notification", func(t *testing.T) {
		got := post(t, server, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		require.Equal(t, http.StatusAccepted, got.status)
		require.Empty(t, got.body)
	})
}

func TestEverySupportedVersion(t *testing.T) {
	server := serve(t, answerEmptyPage, serviceGate)
	for _, v := range []string{"2025-06-18", "2025-11-25"} {
		t.Run(v, func(t *testing.T) {
			handshake := post(t, server, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+v+`","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`, "Mcp-Protocol-Version", "")
			require.Equal(t, http.StatusOK, handshake.status, handshake.body)
			require.Contains(t, handshake.body, `"protocolVersion":"`+v+`"`)
			require.Contains(t, handshake.body, `"capabilities":{"tools":{}}`)
			require.Empty(t, handshake.header.Get("Mcp-Session-Id"))
			text, failed := toolText(t, post(t, server, listCall, "Mcp-Protocol-Version", v))
			require.False(t, failed)
			require.JSONEq(t, emptyPage, text)
		})
	}
	t.Run("2026-07-28", func(t *testing.T) {
		session := connect(t, server, http.Header{"X-Service-Token": {serviceToken}})
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_list_documents", Arguments: map[string]any{}})
		require.NoError(t, err)
		require.False(t, result.IsError)
	})
}

type addHeaders struct{ header http.Header }

func (a addHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for name, values := range a.header {
		r.Header[name] = values
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, server *httptest.Server, header http.Header) *mcp.ClientSession {
	t.Helper()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: server.URL, HTTPClient: &http.Client{Transport: addHeaders{header}}, DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, session.Close()) })
	return session
}

func TestToolsHaveNoAccessToFiles(t *testing.T) {
	server := serve(t, noAPI(t), serviceGate)
	names := func(server *httptest.Server) (names []string) {
		tools, err := connect(t, server, http.Header{"X-Service-Token": {serviceToken}}).ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	require.ElementsMatch(t, []string{"quarry_query", "quarry_list_documents", "quarry_get_document", "quarry_ingest_text", "quarry_delete_document", "quarry_update_document"}, names(server))
	readOnly := serve(t, noAPI(t), serviceGate, func(o *Options) { o.ReadOnly = true })
	require.ElementsMatch(t, []string{"quarry_query", "quarry_list_documents", "quarry_get_document"}, names(readOnly))

	got := post(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_ingest_file","arguments":{"path":"/etc/hosts"}}}`)
	require.Contains(t, got.body, `unknown tool`)
	for _, field := range []string{"path", "file"} {
		text, failed := toolText(t, post(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_ingest_text","arguments":{"content":"a","`+field+`":"/etc/hosts"}}}`))
		require.True(t, failed)
		require.Contains(t, text, "additional properties")
	}
	for _, name := range []string{"quarry_ingest_text", "quarry_delete_document", "quarry_update_document"} {
		got := post(t, readOnly, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":{"content":"a","document_id":"a"}}}`)
		require.Contains(t, got.body, `unknown tool`)
	}
}

func TestCallersAtTheSameTimeKeepTheirOwnCredentials(t *testing.T) {
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		// Every caller asks for a document that has the name of its token.
		id := strings.TrimPrefix(r.URL.Path, "/documents/")
		if got := r.Header.Values("X-Service-Token"); len(got) != 1 || got[0] != id {
			t.Errorf("request for %q carries %q", id, got)
		}
		assert.NoError(t, json.NewEncoder(w).Encode(client.DocumentSummary{ID: id}))
	}, serviceGate, func(o *Options) { o.Concurrency = 64 })
	var callers sync.WaitGroup
	for i := range 16 {
		token := []string{serviceToken, "second-caller"}[i%2]
		callers.Go(func() {
			for range 10 {
				got := post(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_get_document","arguments":{"document_id":"`+token+`"}}}`, "X-Service-Token", token)
				assert.Contains(t, got.body, token)
			}
		})
	}
	callers.Wait()
}

func TestSlots(t *testing.T) {
	started, finish := make(chan struct{}, 8), make(chan struct{})
	var mode atomic.Value
	mode.Store("wait")
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case "error":
			http.Error(w, "no", http.StatusInternalServerError)
		case "abort":
			panic(http.ErrAbortHandler)
		case "wait":
			started <- struct{}{}
			<-finish
			answerEmptyPage(w, r)
		default:
			answerEmptyPage(w, r)
		}
	}, serviceGate, func(o *Options) { o.Concurrency = 2 })
	var held sync.WaitGroup
	for range 2 {
		held.Go(func() { assert.Equal(t, http.StatusOK, post(t, server, listCall).status) })
		<-started
	}
	for _, body := range []string{listCall, listTools} {
		got := post(t, server, body)
		require.Equal(t, http.StatusServiceUnavailable, got.status)
		require.Equal(t, "1", got.header.Get("Retry-After"))
		require.JSONEq(t, `{"error":"overloaded","message":"too many concurrent MCP requests"}`, got.body)
	}
	require.Equal(t, http.StatusUnauthorized, post(t, server, listCall, "X-Service-Token", "wrong").status, "a stranger does not learn about the load")
	close(finish)
	held.Wait()
	for _, m := range []string{"error", "abort", "answer"} {
		mode.Store(m)
		for range 5 {
			require.Equal(t, http.StatusOK, post(t, server, listCall).status, m)
		}
	}
	for range 5 {
		require.Equal(t, http.StatusBadRequest, post(t, server, "[]").status)
	}
}

// A caller that leaves ends its API request with every version of the protocol,
// and its slot is taken until that request has really ended.
func TestCallerThatLeaves(t *testing.T) {
	for _, v := range []string{"2025-06-18", "2025-11-25", "2026-07-28"} {
		t.Run(v, func(t *testing.T) {
			started, ended, finish := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
			server := serve(t, func(_ http.ResponseWriter, r *http.Request) {
				started <- struct{}{}
				<-r.Context().Done()
				ended <- struct{}{}
				<-finish
			}, serviceGate, func(o *Options) { o.Concurrency = 1 })
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			body, headers := listCall, []string{"Mcp-Protocol-Version", v}
			if v == "2026-07-28" {
				body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_list_documents","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`
				headers = append(headers, "Mcp-Method", "tools/call", "Mcp-Name", "quarry_list_documents")
			}
			r := newPost(ctx, t, server, body, headers...)
			left := make(chan struct{})
			go func() {
				defer close(left)
				resp, err := server.Client().Do(r)
				if err == nil {
					_ = resp.Body.Close()
				}
				assert.ErrorIs(t, err, context.Canceled)
			}()
			<-started
			leave()
			<-left
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the API request goes on without its caller")
			}
			require.Equal(t, http.StatusServiceUnavailable, post(t, server, listTools).status, "the work has not ended")
			close(finish)
			require.Eventually(t, func() bool { return post(t, server, listTools).status == http.StatusOK }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestPanicOfAToolEndsOnlyItsRequest(t *testing.T) {
	h, err := New(noAPI(t), serviceGate, Options{Concurrency: 1, CallTimeout: time.Second})
	require.NoError(t, err)
	h.(*handler).tools = func(*client.Client, mcptools.Options) (*mcp.Server, error) {
		s := mcp.NewServer(&mcp.Implementation{Name: "quarry"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "quarry_list_documents"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			panic("private text")
		})
		return s, nil
	}
	server := httptest.NewServer(h)
	defer server.Close()
	for range 2 {
		got := post(t, server, listCall)
		require.Equal(t, http.StatusOK, got.status)
		require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal server error"}}`, got.body)
	}
}

func TestErrorsOfTheAPIKeepTheirTextAndRequestID(t *testing.T) {
	var inner string
	server := serve(t, middleware.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner = r.Header.Get("X-Request-ID")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"overloaded","message":"too many concurrent queries"}`)
	})).ServeHTTP, serviceGate)
	got := post(t, server, listCall, "X-Request-ID", "request-of-the-caller")
	text, failed := toolText(t, got)
	require.True(t, failed)
	require.Equal(t, "503 overloaded: too many concurrent queries (request request-of-the-caller); retry after 1s", text)
	require.Equal(t, "request-of-the-caller", inner)
	require.Equal(t, "request-of-the-caller", got.header.Get("X-Request-ID"))

	got = post(t, server, listCall)
	require.NotEmpty(t, got.header.Get("X-Request-ID"))
	require.Equal(t, got.header.Get("X-Request-ID"), inner)
}

func TestCredentialsAreNotReturned(t *testing.T) {
	soon := func() time.Time { return time.Now().Add(time.Minute) }
	for name, tc := range map[string]struct {
		gate   func(http.HandlerFunc) http.HandlerFunc
		status int
	}{
		"service error": {serviceGate, http.StatusBadRequest}, "service abort": {serviceGate, 0},
		"subject error": {subjectGate(soon), http.StatusBadRequest}, "subject abort": {subjectGate(soon), 0},
	} {
		t.Run(name, func(t *testing.T) {
			server := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(client.ErrorResponse{Error: "echo", Message: r.Header.Get("X-Service-Token") + " " + r.Header.Get("Authorization")})
			}, tc.gate)
			got := post(t, server, listCall, "Authorization", "Bearer "+subjectToken)
			text, failed := toolText(t, got)
			require.True(t, failed)
			for _, secret := range []string{serviceToken, subjectToken, "http://", "127.0.0.1", "/documents"} {
				require.NotContains(t, got.body, secret)
			}
			if tc.status == 0 {
				require.Equal(t, "service unreachable: the request ended without an answer", text)
			}
		})
	}
}

func TestSubjectCredentialIsHandedOver(t *testing.T) {
	for _, scheme := range []string{"Bearer ", "bearer ", "BEARER   "} {
		server := serve(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, []string{serviceToken}, r.Header.Values("X-Service-Token"))
			assert.Equal(t, []string{"Bearer " + subjectToken}, r.Header.Values("Authorization"))
			answerEmptyPage(w, r)
		}, subjectGate(func() time.Time { return time.Now().Add(time.Minute) }))
		_, failed := toolText(t, post(t, server, listCall, "Authorization", scheme+subjectToken))
		require.False(t, failed)
	}
}

// The gate ends its context at the expiry. The answer has to arrive anyway.
func TestCredentialThatExpiresDuringTheCall(t *testing.T) {
	t.Run("in the API", func(t *testing.T) {
		expires := make(chan time.Time, 1)
		server := serve(t, func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(time.Until(<-expires) + 20*time.Millisecond)
			assert.NoError(t, r.Context().Err())
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized","message":"invalid or missing credentials"}`)
		}, subjectGate(func() time.Time {
			at := time.Now().Add(200 * time.Millisecond)
			expires <- at
			return at
		}))
		text, failed := toolText(t, post(t, server, listCall, "Authorization", "Bearer "+subjectToken))
		require.True(t, failed)
		require.Contains(t, text, "401 unauthorized: invalid or missing credentials")
	})
	// Only the API records the refusal, so it has to get the request.
	t.Run("before the API", func(t *testing.T) {
		server := serve(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer "+subjectToken, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized","message":"invalid or missing credentials"}`)
		}, subjectGate(time.Now))
		text, failed := toolText(t, post(t, server, listCall, "Authorization", "Bearer "+subjectToken))
		require.True(t, failed)
		require.Contains(t, text, "401 unauthorized: invalid or missing credentials")
	})
}

func TestToolCallThatTakesTooLong(t *testing.T) {
	server := serve(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, serviceGate,
		func(o *Options) { o.CallTimeout = 50 * time.Millisecond })
	text, failed := toolText(t, post(t, server, listCall))
	require.True(t, failed)
	require.Equal(t, "request timed out", text)
}

// One listing of outdated documents can send any number of API requests.
func TestToolCallWithManyRequestsThatTakesTooLong(t *testing.T) {
	var requests atomic.Int64
	server := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(5 * time.Millisecond)
		_, _ = fmt.Fprintf(w, `{"documents":[],"next_after":"%d"}`, requests.Add(1))
	}, serviceGate, func(o *Options) { o.CallTimeout = 200 * time.Millisecond })
	text, failed := toolText(t, post(t, server, strings.Replace(listCall, `"arguments":{}`, `"arguments":{"outdated_extraction":true}`, 1)))
	require.True(t, failed)
	require.Equal(t, "request timed out", text)
	require.Greater(t, requests.Load(), int64(1))
}

// The API logs a stop of the service as a failure and a caller that left as none.
func TestStopOfTheServiceKeepsItsCause(t *testing.T) {
	stopping := errors.New("the service is stopping")
	started, cause := make(chan struct{}, 1), make(chan error, 1)
	h, err := New(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		cause <- context.Cause(r.Context())
	}), serviceGate, Options{Concurrency: 1, CallTimeout: 5 * time.Second})
	require.NoError(t, err)
	requests, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	server := httptest.NewUnstartedServer(h)
	server.Config.BaseContext = func(net.Listener) context.Context { return requests }
	server.Start()
	defer server.Close()
	go func() {
		<-started
		stop(stopping)
	}()
	post(t, server, listCall)
	require.ErrorIs(t, <-cause, stopping)
}

func TestMetadataNumbersKeepTheirDigits(t *testing.T) {
	const number = "9007199254740993.123456789012345678"
	server := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"document_id":"a","metadata":{"number":`+number+`}}`)
	}, serviceGate)
	got := post(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_get_document","arguments":{"document_id":"a","include_metadata":true}}}`)
	text, failed := toolText(t, got)
	require.False(t, failed, text)
	require.Contains(t, text, number)
}

func TestAnswersAreNotCached(t *testing.T) {
	server := serve(t, answerEmptyPage, serviceGate)
	for _, body := range []string{listCall, listTools} {
		require.Equal(t, "private, no-store", post(t, server, body).header.Get("Cache-Control"))
	}
}

// The SDK keeps the headers of a request for its tools, so it must not get the credentials.
func TestTheSDKDoesNotGetTheCredentials(t *testing.T) {
	h, err := New(noAPI(t), serviceGate, Options{Concurrency: 1, CallTimeout: time.Second})
	require.NoError(t, err)
	var seen http.Header
	h.(*handler).stream = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.Header })
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader([]byte(listCall)))
	r.Header.Set("X-Service-Token", serviceToken)
	r.Header.Set("Authorization", "Bearer "+subjectToken)
	r.Header.Set("MCP-Protocol-Version", version)
	h.ServeHTTP(httptest.NewRecorder(), r)
	require.Equal(t, http.Header{"Mcp-Protocol-Version": {version}}, seen)
}
