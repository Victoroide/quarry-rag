package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func environment(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func execute(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, environment(env), &out, &errOut)
	return code, out.String(), errOut.String()
}

// retrievalServer answers each query with the mode that its text expects.
func retrievalServer(t *testing.T) *httptest.Server {
	t.Helper()
	modes := map[string]string{}
	for _, q := range queries {
		modes[q.query] = strings.ToLower(q.expectedMode)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		_ = json.NewEncoder(w).Encode(map[string]any{"answer": "answer", "mode": modes[in.Query], "chunks_used": 3})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestValidatePassesWhenRetrievalRoutesEveryQuery(t *testing.T) {
	server := retrievalServer(t)
	code, stdout, stderr := execute(t, nil, "-base", server.URL)
	require.Zero(t, code, stderr)
	require.Contains(t, stdout, "PASS - chunks=3, mode=local")
	require.Contains(t, stdout, "Passed: 6 / 6")
	require.Contains(t, stdout, "All validation queries passed!")
}

func TestValidateNamesTheStatusAndMessageOfARefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"wrong token", http.StatusUnauthorized, `{"error":"unauthorized","message":"invalid or missing credentials"}`, "ERROR: HTTP 401 unauthorized: invalid or missing credentials"},
		{"without a message", http.StatusBadGateway, `<html>`, "ERROR: HTTP 502"},
		{"server fault", http.StatusInternalServerError, `{"error":"internal","message":"model unavailable"}`, "ERROR: HTTP 500 internal: model unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			code, stdout, _ := execute(t, nil, "-base", server.URL)
			require.Equal(t, 1, code)
			require.Contains(t, stdout, "  "+tc.want)
			require.Contains(t, stdout, "Failed: 6 / 6")
			require.NotContains(t, stdout, "chunks_used=0", "a refusal is not a fault of retrieval")
			require.NotContains(t, stdout, "mode= (expected")
		})
	}
}

func TestValidateStillReportsAnEmptyRetrieval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"answer":"No relevant information found","mode":"global","chunks_used":0}`))
	}))
	t.Cleanup(server.Close)
	code, stdout, _ := execute(t, nil, "-base", server.URL)
	require.Equal(t, 1, code)
	require.Contains(t, stdout, "FAIL - chunks_used=0 (expected >= 1), mode=global (expected LOCAL), answer contains 'No relevant information found'")
}

func TestValidateFailsWhenTheServiceIsStopped(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	code, stdout, _ := execute(t, nil, "-base", "http://"+address)
	require.Equal(t, 1, code)
	require.Contains(t, stdout, "  ERROR: ")
	require.Contains(t, stdout, "Failed: 6 / 6")
}

func TestValidateFailsWhenTheAnswerDoesNotDecode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	t.Cleanup(server.Close)
	code, stdout, _ := execute(t, nil, "-base", server.URL)
	require.Equal(t, 1, code)
	require.Contains(t, stdout, "ERROR: decode response")
}

func TestValidateSendsTheTokenToTheChosenAddress(t *testing.T) {
	var mu sync.Mutex
	var tokens, paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Service-Token"))
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"answer": "a", "mode": "local", "chunks_used": 1})
	}))
	t.Cleanup(server.Close)
	_, stdout, _ := execute(t, map[string]string{"SERVICE_TOKEN": "secret"}, "-base", server.URL+"/")
	require.Contains(t, stdout, "against "+server.URL+"\n")
	require.Len(t, tokens, len(queries))
	for i := range tokens {
		require.Equal(t, "secret", tokens[i])
		require.Equal(t, "/query", paths[i])
	}
}

func TestValidateReportsARedirectAsTheAnswer(t *testing.T) {
	var forwarded atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	t.Cleanup(other.Close)
	named := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(named.Close)
	code, stdout, _ := execute(t, nil, "-base", named.URL)
	require.Equal(t, 1, code)
	require.Contains(t, stdout, "ERROR: HTTP 307")
	require.Zero(t, forwarded.Load())
}

func TestValidateRefusesAnEmptyAddress(t *testing.T) {
	server := retrievalServer(t)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	code, stdout, stderr := execute(t, map[string]string{"SERVER_PORT": port}, "-base", "")
	require.Equal(t, 2, code)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "-base needs an address")
}

func TestServiceBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string
		env  map[string]string
		want string
		err  string
	}{
		{"default", "", nil, "http://localhost:8081", ""},
		{"port from the environment", "", map[string]string{"SERVER_PORT": "9090"}, "http://127.0.0.1:9090", ""},
		{"host from the environment", "", map[string]string{"SERVER_HOST": "10.0.0.5"}, "http://10.0.0.5:8081", ""},
		{"all interfaces connect through the loopback", "", map[string]string{"SERVER_HOST": "0.0.0.0", "SERVER_PORT": "9090"}, "http://127.0.0.1:9090", ""},
		{"IPv6 listener", "", map[string]string{"SERVER_HOST": "::", "SERVER_PORT": "9090"}, "http://[::1]:9090", ""},
		{"flag wins over the environment", "http://example.test:7000", map[string]string{"SERVER_PORT": "9090"}, "http://example.test:7000", ""},
		{"trailing slash", "http://example.test:7000/", nil, "http://example.test:7000", ""},
		{"port out of range", "", map[string]string{"SERVER_PORT": "70000"}, "", "SERVER_PORT must be between 1 and 65535"},
		{"port not a number", "", map[string]string{"SERVER_PORT": "http"}, "", "SERVER_PORT must be between 1 and 65535"},
		{"flag without a scheme", "localhost:8081", nil, "", "absolute HTTP or HTTPS address"},
		{"flag with credentials", "http://user:pass@localhost:8081", nil, "", "absolute HTTP or HTTPS address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := serviceBase(tc.flag, environment(tc.env))
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestValidateUsesTheServerPortOfTheEnvironment(t *testing.T) {
	server := retrievalServer(t)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	code, stdout, stderr := execute(t, map[string]string{"SERVER_PORT": port})
	require.Zero(t, code, stderr)
	require.Contains(t, stdout, "against http://127.0.0.1:"+port)
}

func TestValidateRefusesMistakesInTheArguments(t *testing.T) {
	code, _, stderr := execute(t, nil, "-base", "not an address")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "absolute HTTP or HTTPS address")
	code, _, stderr = execute(t, map[string]string{"SERVER_PORT": "0"})
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "SERVER_PORT")
	code, _, stderr = execute(t, nil, "extra")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "only flags")
	code, _, _ = execute(t, nil, "-nope")
	require.Equal(t, 2, code)
	code, _, _ = execute(t, nil, "-h")
	require.Zero(t, code)
}
