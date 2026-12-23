package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const (
	mcpToken    = "0123456789abcdef0123456789abcdef"
	listCall    = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quarry_list_documents","arguments":{}}}`
	listedTools = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
)

func mcpConfig(addr string) *config.Config {
	return &config.Config{
		AuthzMode: config.AuthzModeService, ServiceTokens: []string{mcpToken}, ServerHost: "127.0.0.1",
		HTTPReadTimeout: 5 * time.Second, HTTPWriteTimeout: time.Minute, HTTPIdleTimeout: 7 * time.Second,
		MCPHTTP: config.MCPHTTPConfig{Enabled: true, Addr: addr, Concurrency: 2},
	}
}

// openTestMCP opens the endpoint with router in place of the API and returns
// what the start logs.
func openTestMCP(t *testing.T, cfg *config.Config, router http.Handler) (opened httpEndpoint, startLog string) {
	t.Helper()
	var log bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&log, nil)))
	endpoint, err := openMCP(t.Context(), cfg, &api.RouterDeps{Config: cfg}, router)
	require.NoError(t, err)
	t.Cleanup(func() { _ = endpoint.server.Close(); _ = endpoint.listener.Close() })
	return endpoint, log.String()
}

func postMCP(ctx context.Context, addr, message string, header http.Header) (status int, answer string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/mcp", strings.NewReader(message))
	if err != nil {
		return 0, "", err
	}
	req.Header = header.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), err
}

func TestMCPListenerServesItsCallersOnly(t *testing.T) {
	cfg := mcpConfig("127.0.0.1:0")
	cfg.MCPHTTP.ReadOnly = true
	cfg.MCPHTTP.AllowedOrigins = []string{"http://localhost:3000"}
	endpoint, log := openTestMCP(t, cfg, http.NotFoundHandler())
	go func() { _ = endpoint.server.Serve(endpoint.listener) }()
	require.Contains(t, log, `"msg":"starting MCP server","address":"127.0.0.1:0","read_only":true`)
	require.NotContains(t, log, "WARN")

	addr := endpoint.listener.Addr().String()
	for _, tc := range []struct {
		name   string
		header http.Header
		status int
		want   string
	}{
		{"with a service token", http.Header{"X-Service-Token": {mcpToken}}, http.StatusOK, "quarry_query"},
		{"without a service token", http.Header{}, http.StatusUnauthorized, ""},
		{"with an allowed origin", http.Header{"X-Service-Token": {mcpToken}, "Origin": {"http://localhost:3000"}}, http.StatusOK, "quarry_query"},
		{"with another origin", http.Header{"X-Service-Token": {mcpToken}, "Origin": {"http://localhost:3001"}}, http.StatusForbidden, "origin not allowed"},
		{"with headers above the limit", http.Header{"X-Service-Token": {mcpToken}, "X-Filler": {strings.Repeat("a", 40<<10)}}, http.StatusRequestHeaderFieldsTooLarge, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, answer, err := postMCP(t.Context(), addr, listedTools, tc.header)
			require.NoError(t, err)
			require.Equal(t, tc.status, status, answer)
			require.Contains(t, answer, tc.want)
			require.NotContains(t, answer, `"name":"quarry_delete_document"`, "MCP_HTTP_READ_ONLY leaves out the tools that write")
			require.NotContains(t, answer, `"name":"quarry_update_document"`, "MCP_HTTP_READ_ONLY leaves out the tools that write")
		})
	}
}

func TestMCPServerHasTheTimeoutsOfTheAPI(t *testing.T) {
	cfg := mcpConfig("127.0.0.1:0")
	srv, apiSrv := newMCPServer(cfg, http.NotFoundHandler()), newAPIServer(cfg, http.NotFoundHandler())
	require.Equal(t, apiSrv.ReadTimeout, srv.ReadTimeout)
	require.Equal(t, apiSrv.ReadHeaderTimeout, srv.ReadHeaderTimeout)
	require.Equal(t, apiSrv.WriteTimeout, srv.WriteTimeout)
	require.Equal(t, apiSrv.IdleTimeout, srv.IdleTimeout)
	require.NotZero(t, srv.ReadTimeout, "only this limit ends a request whose body never arrives")
}

func TestMCPListenerWarnsBeyondLoopback(t *testing.T) {
	_, log := openTestMCP(t, mcpConfig("localhost:0"), http.NotFoundHandler())
	require.NotContains(t, log, `"level":"WARN"`, "the address that opened decides, not the text of the setting")
	_, log = openTestMCP(t, mcpConfig("0.0.0.0:0"), http.NotFoundHandler())
	require.Equal(t, 1, strings.Count(log, `"level":"WARN"`), log)
	require.Contains(t, log, "MCP_HTTP_ADDR")
	require.Contains(t, log, "TLS proxy")
	require.Contains(t, log, `"opened":"`, "a host name in the setting does not tell which address it means")
}

// The router holds two calls, which is the configured number.
func TestMCPListenerRefusesACallAboveTheConfiguredNumber(t *testing.T) {
	started, release := make(chan struct{}, 3), make(chan struct{})
	endpoint, _ := openTestMCP(t, mcpConfig("127.0.0.1:0"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"documents":[],"next_after":null}`)
	}))
	go func() { _ = endpoint.server.Serve(endpoint.listener) }()
	addr, header := endpoint.listener.Addr().String(), http.Header{"X-Service-Token": {mcpToken}}
	statuses := make(chan int, 2)
	for range 2 {
		go func() {
			status, _, _ := postMCP(context.WithoutCancel(t.Context()), addr, listCall, header)
			statuses <- status
		}()
	}
	<-started
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	status, answer, err := postMCP(ctx, addr, listCall, header)
	close(release)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, status, answer)
	require.Equal(t, http.StatusOK, <-statuses)
	require.Equal(t, http.StatusOK, <-statuses)
}

func TestMCPCallEndsAfterTheWriteTimeoutWithAnAnswer(t *testing.T) {
	cfg := mcpConfig("127.0.0.1:0")
	cfg.HTTPWriteTimeout = 200 * time.Millisecond
	endpoint, _ := openTestMCP(t, cfg, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	go func() { _ = endpoint.server.Serve(endpoint.listener) }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	status, answer, err := postMCP(ctx, endpoint.listener.Addr().String(), listCall, http.Header{"X-Service-Token": {mcpToken}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, answer, `"isError":true`)
	require.Contains(t, answer, "timed out")
}

func TestMCPListenFailureNamesTheSetting(t *testing.T) {
	held, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	cfg := mcpConfig(held.Addr().String())
	_, err = openMCP(t.Context(), cfg, &api.RouterDeps{Config: cfg}, http.NotFoundHandler())
	require.ErrorContains(t, err, "MCP_HTTP_ADDR")
	require.NotContains(t, err.Error(), held.Addr().String(), "the message must not repeat the configured address")
}

func TestMCPNeedsAServiceTokenToOpen(t *testing.T) {
	cfg := mcpConfig("127.0.0.1:0")
	cfg.ServiceTokens = nil
	_, err := openMCP(t.Context(), cfg, &api.RouterDeps{Config: cfg}, http.NotFoundHandler())
	require.ErrorContains(t, err, "service token")
}

// serveWithMCP runs serve with an API and an MCP endpoint whose tool calls reach
// router, and returns the address of the endpoint and the result of serve.
func serveWithMCP(ctx context.Context, t *testing.T, router http.Handler) (mcpAddr string, stopped <-chan error) {
	t.Helper()
	cfg := mcpConfig("127.0.0.1:0")
	endpoint, err := openMCP(ctx, cfg, &api.RouterDeps{Config: cfg}, router)
	require.NoError(t, err)
	listener, err := listenAPI(ctx, "127.0.0.1:0")
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() {
		result <- serve(ctx, newAPIServer(cfg, router), listener, handler.NewProbes(nil, nil, nil, time.Minute), 0, endpoint)
	}()
	return endpoint.listener.Addr().String(), result
}

func TestStopWaitsForARunningMCPCall(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	release := make(chan struct{})
	addr, result := serveWithMCP(ctx, t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stop()
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"documents":[],"next_after":null}`)
	}))
	answered := make(chan string, 1)
	go func() {
		status, answer, err := postMCP(context.WithoutCancel(ctx), addr, listCall, http.Header{"X-Service-Token": {mcpToken}})
		answered <- fmt.Sprint(status, " ", answer, err)
	}()
	<-ctx.Done()
	select {
	case err := <-result:
		t.Fatalf("the server stopped before the running call ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	answer := <-answered
	require.Contains(t, answer, "200 ")
	require.Contains(t, answer, `\"documents\":[]`)
	require.NotContains(t, answer, `"isError":true`)
	require.NoError(t, <-result)
}

// TestAnMCPCallThatOutlivesTheGracePeriodIsEnded takes the whole grace period of serve.
func TestAnMCPCallThatOutlivesTheGracePeriodIsEnded(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cause := make(chan error, 1)
	addr, result := serveWithMCP(ctx, t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		stop()
		<-r.Context().Done()
		cause <- context.Cause(r.Context())
	}))
	go func() {
		_, _, _ = postMCP(context.WithoutCancel(ctx), addr, listCall, http.Header{"X-Service-Token": {mcpToken}})
	}()
	<-ctx.Done()
	started := time.Now()
	require.ErrorIs(t, <-result, context.DeadlineExceeded)
	require.ErrorIs(t, <-cause, errServiceStopping, "the API must not take the stop for a caller that left")
	require.InDelta(t, 15, time.Since(started).Seconds(), 3, "the listeners share one grace period")
}

// Both listeners are served, so both give a request that the stop ends its cause.
func TestEveryListenerNamesTheStopAsTheCause(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	causes, started := make(chan error, 2), make(chan struct{}, 2)
	root := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		causes <- context.Cause(r.Context())
	})
	cfg := mcpConfig("127.0.0.1:0")
	var listeners []net.Listener
	for range 2 {
		listener, err := listenAPI(ctx, "127.0.0.1:0")
		require.NoError(t, err)
		listeners = append(listeners, listener)
		go func() { _, _, _ = postMCP(context.WithoutCancel(ctx), listener.Addr().String(), "", http.Header{}) }()
	}
	result := make(chan error, 1)
	go func() {
		result <- serve(ctx, newAPIServer(cfg, root), listeners[0], handler.NewProbes(nil, nil, nil, time.Minute), 0, httpEndpoint{newMCPServer(cfg, root), listeners[1]})
	}()
	<-started
	<-started
	stop()
	require.ErrorIs(t, <-result, context.DeadlineExceeded)
	require.ErrorIs(t, <-causes, errServiceStopping)
	require.ErrorIs(t, <-causes, errServiceStopping)
}
