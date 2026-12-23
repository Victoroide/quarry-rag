package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	wantRepeatWithID = "; the service may have accepted the document. Repeating this call with the same document_id is safe"
	wantRepeatText   = "; the service may have accepted the text, which has no name to find it by in quarry_list_documents. Sending it again can store a second copy, so ask the user first"
	wantRepeatFile   = "; the service may have accepted the file. Look for its file_name and a recent created_at on every page of quarry_list_documents. If it is not there, ask the user before sending it again, because that can store a second copy"
)

func TestTimeoutSaysWhetherTheDocumentMayBeAccepted(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer s.Close()
	root := t.TempDir()
	path := filepath.Join(root, "sample.txt")
	require.NoError(t, os.WriteFile(path, []byte("synthetic text"), 0o600))
	cs := connectServer(t, config{baseURL: s.URL, timeout: 50 * time.Millisecond, fileRoots: []string{root}})
	for _, tc := range []struct {
		tool      string
		arguments map[string]any
		want      string
	}{
		{"quarry_ingest_text", map[string]any{"content": "synthetic text"}, "request timed out" + wantRepeatText},
		{"quarry_ingest_file", map[string]any{"path": path}, "request timed out" + wantRepeatFile},
		{"quarry_ingest_text", map[string]any{"content": "synthetic text", "document_id": mcpDeleteID}, "request timed out" + wantRepeatWithID},
		{"quarry_ingest_file", map[string]any{"path": path, "document_id": mcpDeleteID}, "request timed out" + wantRepeatWithID},
		{"quarry_query", map[string]any{"query": "synthetic question"}, "request timed out"},
		{"quarry_list_documents", map[string]any{}, "request timed out"},
		{"quarry_get_document", map[string]any{"document_id": mcpDeleteID}, "request timed out"},
		{"quarry_delete_document", map[string]any{"document_id": mcpDeleteID}, "request timed out"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.arguments})
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.Equal(t, tc.want, result.Content[0].(*mcp.TextContent).Text)
		})
	}
}

func TestLostConnectionSaysWhetherTheDocumentMayBeAccepted(t *testing.T) {
	call := func(t *testing.T, baseURL, tool string, arguments map[string]any) string {
		t.Helper()
		cs := connectServer(t, config{baseURL: baseURL, timeout: 5 * time.Second})
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
		require.NoError(t, err)
		require.True(t, result.IsError)
		return result.Content[0].(*mcp.TextContent).Text
	}
	text := map[string]any{"content": "synthetic text"}
	const partial = "HTTP/1.1 202 Accepted\r\nContent-Type: application/json\r\nContent-Length: 90\r\n\r\n{\"document_id\":"
	for name, answer := range map[string]string{
		"no answer":          "",
		"answer cut short":   partial,
		"empty answer":       "HTTP/1.1 202 Accepted\r\nContent-Length: 0\r\n\r\n",
		"broken chunk":       "HTTP/1.1 202 Accepted\r\nTransfer-Encoding: chunked\r\n\r\nnot a size\r\n",
		"answer is not JSON": "HTTP/1.1 202 Accepted\r\nContent-Length: 6\r\n\r\n<html>",
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				connection, _, err := w.(http.Hijacker).Hijack()
				if !assert.NoError(t, err) {
					return
				}
				_, _ = io.WriteString(connection, answer)
				_ = connection.Close()
			}))
			defer s.Close()
			assert.Contains(t, call(t, s.URL, "quarry_ingest_text", text), wantRepeatText)
			assert.NotContains(t, call(t, s.URL, "quarry_query", map[string]any{"query": "synthetic question"}), "accepted")
		})
	}
	t.Run("reset during the answer", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusAccepted,
				Header:        http.Header{"Content-Type": {"application/json"}},
				ContentLength: 90,
				Body:          resetBody{strings.NewReader(`{"document_id":`)},
			}, nil
		})
		api, err := client.New("http://service.invalid", client.WithHTTPClient(&http.Client{Transport: transport}))
		require.NoError(t, err)
		response, err := api.Ingest(t.Context(), client.IngestRequest{Content: "synthetic text"})
		_, err = ingestionResult(response, err, "", repeatText)
		require.Error(t, err)
		assert.Contains(t, toolErrorMessage(err, ""), "accepted")
	})
	t.Run("timeout while the answer arrives", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusAccepted)
			assert.NoError(t, http.NewResponseController(w).Flush())
			<-r.Context().Done()
		}))
		defer s.Close()
		cs := connectServer(t, config{baseURL: s.URL, timeout: 200 * time.Millisecond})
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_ingest_text", Arguments: text})
		require.NoError(t, err)
		require.Equal(t, "request timed out"+wantRepeatText, result.Content[0].(*mcp.TextContent).Text)
	})
	t.Run("never connected", func(t *testing.T) {
		s := httptest.NewServer(http.NotFoundHandler())
		s.Close()
		message := call(t, s.URL, "quarry_ingest_text", text)
		assert.Contains(t, message, "service unreachable: ")
		assert.NotContains(t, message, "accepted")
	})
	t.Run("proxy is down", func(t *testing.T) {
		s := httptest.NewServer(http.NotFoundHandler())
		s.Close()
		proxy, err := url.Parse(s.URL)
		require.NoError(t, err)
		api, err := client.New("http://service.invalid", client.WithHTTPClient(&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}))
		require.NoError(t, err)
		response, err := api.Ingest(t.Context(), client.IngestRequest{Content: "synthetic text"})
		_, err = ingestionResult(response, err, "", repeatText)
		require.ErrorContains(t, err, "proxyconnect")
		assert.NotContains(t, toolErrorMessage(err, ""), "accepted")
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		s := httptest.NewUnstartedServer(http.NotFoundHandler())
		s.Config.ErrorLog = log.New(io.Discard, "", 0)
		s.StartTLS()
		defer s.Close()
		message := call(t, s.URL, "quarry_ingest_text", text)
		assert.Contains(t, message, "certificate")
		assert.NotContains(t, message, "accepted")
	})
	t.Run("missing credential", func(t *testing.T) {
		cs := connectServer(t, config{baseURL: "http://127.0.0.1", timeout: time.Second, token: "synthetic-token", subjectTokenFile: filepath.Join(t.TempDir(), "missing")})
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_ingest_text", Arguments: text})
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.NotContains(t, result.Content[0].(*mcp.TextContent).Text, "accepted")
	})
	t.Run("refused by the service", func(t *testing.T) {
		s := httptest.NewServer(http.NotFoundHandler())
		defer s.Close()
		assert.NotContains(t, call(t, s.URL, "quarry_ingest_text", text), "accepted")
	})
}

func TestDescriptionsExplainRepeatedCalls(t *testing.T) {
	cs := connectServer(t, config{baseURL: "http://127.0.0.1", timeout: time.Second, fileRoots: []string{t.TempDir()}})
	list, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	repeatable := []string{"Outside grants mode", "new UUID", "In grants mode", "reservation", "404 document not found"}
	want := map[string]struct {
		argument string
		terms    []string
	}{
		"quarry_ingest_text":     {"document_id", repeatable},
		"quarry_ingest_file":     {"document_id", repeatable},
		"quarry_delete_document": {"incarnation", []string{"does not match", "was replaced", "check the new document before deleting it"}},
	}
	for _, tool := range list.Tools {
		expected, ok := want[tool.Name]
		if !ok {
			continue
		}
		delete(want, tool.Name)
		encoded, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var schema struct {
			Properties map[string]struct{ Description string }
		}
		require.NoError(t, json.Unmarshal(encoded, &schema))
		for _, term := range expected.terms {
			assert.Contains(t, schema.Properties[expected.argument].Description, term, tool.Name)
		}
	}
	assert.Empty(t, want, "tools are missing")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// resetBody returns its data and then a connection reset, as a read of the
// answer does after the status line has arrived.
type resetBody struct{ rest io.Reader }

func (b resetBody) Read(p []byte) (int, error) {
	n, err := b.rest.Read(p)
	if errors.Is(err, io.EOF) {
		err = &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	}
	return n, err
}

func (resetBody) Close() error { return nil }
