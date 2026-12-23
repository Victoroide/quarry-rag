package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// freeAddr returns a loopback address that nothing listens on.
func freeAddr(t *testing.T) (addr, port string) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	return listener.Addr().String(), strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
}

// startOfflineServer runs the server in offline mode until stop is called and
// waits until it is ready.
func startOfflineServer(t *testing.T, env map[string]string) (apiAddr string, stop func() error) {
	t.Helper()
	dsn := pgtest.StartVector(t)
	apiAddr, apiPort := freeAddr(t)
	setOfflineStart(t, map[string]string{
		"DATABASE_URL": dsn, "SERVICE_TOKEN": mcpToken, "SERVER_HOST": "127.0.0.1", "SERVER_PORT": apiPort, "SHUTDOWN_DRAIN_DELAY": "0s", "INGEST_POLL_INTERVAL": "100ms",
	})
	for key, value := range env {
		t.Setenv(key, value)
	}
	testutil.RestoreDefaultLogger(t)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := runServer(ctx)
		result <- err
	}()
	stop = func() error {
		cancel()
		err := <-result
		result <- err
		return err
	}
	t.Cleanup(func() { _ = stop() })
	require.Eventually(t, func() bool { return getStatus(t, apiAddr, "/readyz") == http.StatusOK }, 30*time.Second, 50*time.Millisecond)
	return apiAddr, stop
}

// getStatus returns 0 when nothing answers.
func getStatus(t *testing.T, addr, path string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodGet, "http://"+addr+path, http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

type withServiceToken struct{}

func (withServiceToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Service-Token", mcpToken)
	return http.DefaultTransport.RoundTrip(r)
}

func TestServerWithPostgresServesMCPClients(t *testing.T) {
	mcpAddr, _ := freeAddr(t)
	apiAddr, stop := startOfflineServer(t, map[string]string{"MCP_HTTP_ENABLED": "true", "MCP_HTTP_ADDR": mcpAddr})

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + mcpAddr + "/mcp", HTTPClient: &http.Client{Transport: withServiceToken{}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	require.ElementsMatch(t, []string{"quarry_delete_document", "quarry_get_document", "quarry_ingest_text", "quarry_list_documents", "quarry_query", "quarry_update_document"}, names)

	call := func(tool string, arguments map[string]any) map[string]any {
		t.Helper()
		result, callErr := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
		require.NoError(t, callErr)
		data, callErr := json.Marshal(result)
		require.NoError(t, callErr)
		require.False(t, result.IsError, "%s", data)
		data, callErr = json.Marshal(result.StructuredContent)
		require.NoError(t, callErr)
		var answer map[string]any
		require.NoError(t, json.Unmarshal(data, &answer))
		return answer
	}
	const text = "The storage engine keeps three copies of every record."
	id, _ := call("quarry_ingest_text", map[string]any{"content": text})["document_id"].(string)
	require.NotEmpty(t, id)
	require.Eventually(t, func() bool {
		return call("quarry_get_document", map[string]any{"document_id": id})["status"] == "completed"
	}, 20*time.Second, 100*time.Millisecond)
	require.NotEmpty(t, call("quarry_query", map[string]any{"query": text})["chunks"])
	require.Equal(t, "legal", call("quarry_update_document", map[string]any{"document_id": id, "set_metadata": map[string]any{"department": "legal"}})["metadata"].(map[string]any)["department"])
	require.Equal(t, "legal", call("quarry_get_document", map[string]any{"document_id": id, "include_metadata": true})["metadata"].(map[string]any)["department"], "the change is stored")
	call("quarry_delete_document", map[string]any{"document_id": id})
	require.Empty(t, call("quarry_list_documents", map[string]any{})["documents"])

	require.Equal(t, http.StatusNotFound, getStatus(t, apiAddr, "/mcp"), "the API listener does not serve MCP")
	require.Equal(t, http.StatusNotFound, getStatus(t, mcpAddr, "/readyz"), "the MCP listener serves nothing else")
	require.Equal(t, http.StatusNotFound, getStatus(t, mcpAddr, "/documents"), "the MCP listener does not serve the API")
	require.NoError(t, stop())
	require.Zero(t, getStatus(t, mcpAddr, "/mcp"), "the stop closes the listener")
}

func TestServerWithPostgresOpensNoMCPListenerByDefault(t *testing.T) {
	mcpAddr, _ := freeAddr(t)
	apiAddr, stop := startOfflineServer(t, map[string]string{"MCP_HTTP_ADDR": mcpAddr})
	require.Zero(t, getStatus(t, mcpAddr, "/mcp"))
	require.Equal(t, http.StatusNotFound, getStatus(t, apiAddr, "/mcp"))
	require.NoError(t, stop())
}
