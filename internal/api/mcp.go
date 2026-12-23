package api

import (
	"errors"
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/mcphttp"
)

// NewMCPHandler returns a handler that serves the MCP tools at POST /mcp. A
// request passes the gate of the data routes, and its tool calls go to router,
// which must be the handler that NewRouter returned for the same deps.
func NewMCPHandler(deps *RouterDeps, router http.Handler, opts mcphttp.Options) (http.Handler, error) {
	tokens := serviceTokens(deps.Config)
	if len(tokens) == 0 {
		return nil, errors.New("MCP over HTTP needs a service token")
	}
	endpoint, err := mcphttp.New(router, dataGate(deps, tokens), opts)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	if deps.Config.MCPHTTP.OAuthDiscovery {
		if endpoint, err = publishAuthorizationServer(mux, endpoint, deps.Config); err != nil {
			return nil, err
		}
	}
	mux.Handle("POST /mcp", endpoint)
	return observe(deps, mux), nil
}
