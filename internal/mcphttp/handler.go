// Package mcphttp answers Model Context Protocol requests over HTTP. A tool call
// runs as an ordinary request to the API with the credentials of its caller, so
// the API alone decides what the caller may do. Nothing is kept between requests.
package mcphttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/mcptools"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options sets the limits of the handler.
type Options struct {
	// AllowedOrigins are the exact values of the Origin header that are accepted.
	// A request without the header does not come from a page of another site.
	AllowedOrigins []string
	// Concurrency is the number of requests that are answered at the same time.
	Concurrency int
	// CallTimeout limits a tool call, with all the API requests that it sends.
	CallTimeout time.Duration
	// ReadOnly leaves out the tools that ingest, delete or change documents.
	ReadOnly bool
}

// protocolVersions are the versions of the protocol that forbid batches.
var protocolVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18"}

type (
	admissionKey struct{}
	serverKey    struct{}
)

type handler struct {
	api     http.Handler
	opts    Options
	gated   http.HandlerFunc
	slots   chan struct{}
	large   chan struct{}
	schemas *mcp.SchemaCache
	tools   func(*client.Client, mcptools.Options) (*mcp.Server, error)
	stream  http.Handler
}

// New returns a handler for one path. gate is the credential check of the API's
// data routes, and every request passes it. api receives the requests of the
// tools and checks the same credentials again.
func New(api http.Handler, gate func(http.HandlerFunc) http.HandlerFunc, opts Options) (http.Handler, error) {
	if opts.Concurrency < 1 || opts.CallTimeout <= 0 {
		return nil, errors.New("MCP over HTTP needs a positive concurrency and call timeout")
	}
	opts.AllowedOrigins = slices.Clone(opts.AllowedOrigins)
	h := &handler{
		api: api, opts: opts,
		slots: make(chan struct{}, opts.Concurrency), large: make(chan struct{}, largeBodySlots),
		schemas: mcp.NewSchemaCache(), tools: mcptools.New,
	}
	h.gated = gate(admit)
	h.stream = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		server, _ := r.Context().Value(serverKey{}).(*mcp.Server)
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, MaxRequestBodyBytes: maxBodyBytes,
	})
	return h, nil
}

// admission is what the gate decided about one request.
type admission struct {
	granted bool
	// subject tells that the caller also has a subject credential, in grants mode.
	subject bool
}

// admit runs behind the gate, so it is reached only by a request that has passed.
func admit(_ http.ResponseWriter, r *http.Request) {
	decision, ok := r.Context().Value(admissionKey{}).(*admission)
	if !ok {
		return
	}
	decision.granted = true
	_, decision.subject = middleware.SubjectFromContext(r.Context())
}

// ServeHTTP refuses pages of other sites, then asks the gate, which answers
// itself when it refuses. The gate gives admit a copy of the request without its
// credentials, whose context ends when they expire. The answer must still be
// written then, so the request goes on as it was received.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if origins := r.Header.Values("Origin"); len(origins) > 1 || len(origins) == 1 && !slices.Contains(h.opts.AllowedOrigins, origins[0]) {
		writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
		return
	}
	var decision admission
	h.gated(w, r.WithContext(context.WithValue(r.Context(), admissionKey{}, &decision)))
	if decision.granted {
		h.answer(w, r, decision.subject)
	}
}

// answer handles a request that the gate has admitted. A request takes its slot
// when its message is complete, so that a slow sender takes none from others.
func (h *handler) answer(w http.ResponseWriter, r *http.Request, subject bool) {
	incoming := &largeBody{ReadCloser: r.Body, slots: h.large}
	defer incoming.release()
	body, ok := readMessage(w, r, incoming)
	if !ok {
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		overloaded(w, "too many concurrent MCP requests")
		return
	}
	server, err := h.newServer(r, subject)
	if err != nil {
		slog.ErrorContext(r.Context(), "build the MCP server of a request")
		writeError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	forwarded := r.WithContext(context.WithValue(r.Context(), serverKey{}, server))
	forwarded.Header = r.Header.Clone()
	forwarded.Header.Del("X-Service-Token")
	forwarded.Header.Del("Authorization")
	forwarded.Body, forwarded.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	h.stream.ServeHTTP(uncachedWriter{w}, forwarded)
}

// newServer returns a server for one request. Its tools send the credentials of
// that request, and only those.
func (h *handler) newServer(r *http.Request, subject bool) (*mcp.Server, error) {
	token := r.Header.Get("X-Service-Token")
	options := []client.Option{
		client.WithServiceToken(token),
		client.WithHTTPClient(&http.Client{Transport: newTransport(h.api, r)}),
		client.WithExactMetadataNumbers(),
	}
	if subject {
		_, bearer, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		// A client refuses an expired credential itself. This one must not, because
		// only the API records the refusal.
		credential := client.SubjectCredential{Token: strings.TrimLeft(bearer, " "), ExpiresAt: time.Now().Add(2 * h.opts.CallTimeout)}
		options = append(options, client.WithSubjectCredentialProvider(func(context.Context) (client.SubjectCredential, error) {
			return credential, nil
		}))
	}
	api, err := client.New(apiURL, options...)
	if err != nil {
		return nil, fmt.Errorf("API client: %w", err)
	}
	server, err := h.tools(api, mcptools.Options{
		Token: token, ReadOnly: h.opts.ReadOnly, ProtocolVersions: protocolVersions, Schemas: h.schemas,
		// The tools never change, so there is no change to announce.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	if err != nil {
		return nil, err
	}
	server.AddReceivingMiddleware(confine(r.Context(), h.opts.CallTimeout))
	return server, nil
}

// confine ends a method after limit, or when its caller leaves, which the SDK
// does only for the newest protocol version, and answers a panic with an error.
// The SDK runs methods in goroutines of its own, where a panic would end the
// process. caller is the context of the HTTP request.
func confine(caller context.Context, limit time.Duration) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
			ctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			defer context.AfterFunc(caller, cancel)()
			defer func() {
				if recover() != nil {
					slog.ErrorContext(caller, "MCP request panicked")
					result, err = nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal server error"}
				}
			}()
			return next(ctx, method, req)
		}
	}
}

// uncachedWriter keeps answers out of caches, as the API does in grants mode.
// The SDK would set a weaker rule.
type uncachedWriter struct{ http.ResponseWriter }

func (w uncachedWriter) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.ResponseWriter.WriteHeader(status)
}

func (w uncachedWriter) Write(p []byte) (int, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	return w.ResponseWriter.Write(p)
}

func (w uncachedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func overloaded(w http.ResponseWriter, message string) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, "overloaded", message)
}

// writeError answers with the error envelope of the API.
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(client.ErrorResponse{Error: code, Message: message})
}
