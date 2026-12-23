package mcphttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"

	"github.com/Victoroide/quarry-rag/internal/logctx"
)

// apiURL is the base address of the API inside the process. Its host is a name
// that is never resolved, because transport opens no connection.
const apiURL = "http://api"

// The texts of these errors reach the caller of a tool.
var (
	errNotSent  = errors.New("the request could not be sent")
	errNoAnswer = errors.New("the request ended without an answer")
)

// transport hands the requests of one caller to the API in the same process. It
// adds no credential, so a request has only those that its client has set.
type transport struct {
	api http.Handler
	// requestID and remoteAddr are those of the caller, so that the log lines of
	// both requests can be matched.
	requestID, remoteAddr string
	// cause tells why the request of the caller ended, or nil while it lasts.
	cause func() error
}

func newTransport(api http.Handler, caller *http.Request) *transport {
	ctx := caller.Context()
	return &transport{api, logctx.RequestID(ctx), caller.RemoteAddr, func() error { return context.Cause(ctx) }}
}

// RoundTrip runs the request in the API and returns its complete answer.
func (t *transport) RoundTrip(req *http.Request) (answer *http.Response, err error) {
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	// The API sees a client that stops waiting as one that has left, as it does
	// over a connection, so a time limit of the client does not look like its own.
	// A stop of the service keeps its cause, so it does not look like a caller
	// that left.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(req.Context()))
	defer cancel(nil)
	defer context.AfterFunc(req.Context(), func() { cancel(t.cause()) })()
	if ended := req.Context().Err(); ended != nil {
		return nil, notSent(ended)
	}
	target, err := url.ParseRequestURI(req.URL.RequestURI())
	if err != nil {
		return nil, notSent(errNotSent)
	}
	body := req.Body
	if body == nil {
		body = http.NoBody
	}
	header := req.Header.Clone()
	header.Set("X-Request-ID", t.requestID)
	received := (&http.Request{
		Method: req.Method, URL: target, RequestURI: req.URL.RequestURI(), Host: req.URL.Host,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: body, ContentLength: req.ContentLength, RemoteAddr: t.remoteAddr,
	}).WithContext(ctx)

	// This goroutine is not one of net/http, so a panic would end the process.
	defer func() {
		if reason := recover(); reason != nil {
			if aborted, ok := reason.(error); !ok || !errors.Is(aborted, http.ErrAbortHandler) {
				slog.ErrorContext(ctx, "API request of a tool call panicked")
			}
			answer, err = nil, errNoAnswer
		}
	}()
	var w responseBuffer
	t.api.ServeHTTP(&w, received)
	if w.status == 0 {
		if ended := req.Context().Err(); ended != nil {
			return nil, ended
		}
		w.WriteHeader(http.StatusOK)
	}
	return &http.Response{
		Status: fmt.Sprintf("%d %s", w.status, http.StatusText(w.status)), StatusCode: w.status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: w.sent, Body: io.NopCloser(&w.body), ContentLength: int64(w.body.Len()), Request: req,
	}, nil
}

// notSent marks a request that never reached the API, as a failed connection
// does, so that its caller is not told that a document may have been accepted.
func notSent(err error) error { return &net.OpError{Op: "dial", Net: "api", Err: err} }

// responseBuffer keeps an answer in memory. It has no Unwrap and no deadline
// methods, so that the API cannot reach the connection of the caller through it.
type responseBuffer struct {
	header, sent http.Header
	status       int
	body         bytes.Buffer
}

func (w *responseBuffer) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *responseBuffer) WriteHeader(status int) {
	if w.status != 0 || status < http.StatusOK {
		return
	}
	w.status, w.sent = status, w.Header().Clone()
}

func (w *responseBuffer) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}
