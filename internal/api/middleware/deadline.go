package middleware

import (
	"io"
	"net/http"
	"sync"
	"time"
)

// ResponseDeadline starts the server's write timeout when the handler starts
// its response rather than when the request headers arrive. net/http counts the
// request body and the handler's work against the write timeout, so a request
// whose body or work outlasts it would lose the response to work that already
// took effect. HTTP_READ_TIMEOUT bounds the body and each handler bounds its own
// work. A handler that sets a write deadline itself keeps it.
//
// Writes that come before the response keep a bound of one write timeout each:
// the 100 Continue that net/http sends when the handler first reads a body sent
// with "Expect: 100-continue", and informational (1xx) headers. The deadline is
// lifted again after each of them.
//
// It must wrap every other middleware so that its controller reaches the
// server's own response writer.
func ResponseDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv, _ := r.Context().Value(http.ServerContextKey).(*http.Server)
		if srv == nil || srv.WriteTimeout <= 0 {
			next.ServeHTTP(w, r)
			return
		}
		controller := http.NewResponseController(w)
		if controller.SetWriteDeadline(time.Time{}) != nil {
			next.ServeHTTP(w, r)
			return
		}
		writer := &deadlineWriter{ResponseWriter: w, controller: controller, timeout: srv.WriteTimeout}
		defer writer.start()
		// net/http answers 417 to an HTTP/1.x request whose Expect header does
		// not ask for 100 Continue, before any handler runs, so every Expect
		// header that arrives here asks for it. Over HTTP/2 the server sends
		// 100 Continue itself, and a stream deadline that passed during the
		// body read would reset the stream.
		if r.ProtoMajor == 1 && r.Body != nil && r.Body != http.NoBody && r.Header.Get("Expect") != "" {
			r = r.WithContext(r.Context())
			r.Body = &continueBody{ReadCloser: r.Body, writer: writer}
		}
		next.ServeHTTP(writer, r)
	})
}

// deadlineWriter sets the write deadline before the first byte of the response.
type deadlineWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration

	mu      sync.Mutex
	started bool
	guards  int
}

// start sets the deadline once, when the response starts.
func (w *deadlineWriter) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		w.started = true
		_ = w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	}
}

// guard bounds a write made before the response starts by one write timeout,
// then lifts the bound unless the response started meanwhile.
func (w *deadlineWriter) guard(write func()) {
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		write()
		return
	}
	w.guards++
	_ = w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.guards--
		if !w.started && w.guards == 0 {
			_ = w.controller.SetWriteDeadline(time.Time{})
		}
	}()
	write()
}

func (w *deadlineWriter) WriteHeader(code int) {
	// net/http writes informational headers at once and keeps the response
	// open for the final status; 101 switches protocols and is final.
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		w.guard(func() { w.ResponseWriter.WriteHeader(code) })
		return
	}
	w.start()
	w.ResponseWriter.WriteHeader(code)
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.start()
	return w.ResponseWriter.Write(p)
}

// FlushError sends buffered data after setting the deadline.
func (w *deadlineWriter) FlushError() error {
	w.start()
	return w.controller.Flush()
}

// SetWriteDeadline replaces the deadline this writer would set.
func (w *deadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.started = true
	return w.controller.SetWriteDeadline(deadline)
}

// Unwrap returns the wrapped writer for http.ResponseController.
func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// continueBody bounds the first read of a body sent with "Expect: 100-continue",
// during which net/http writes 100 Continue.
type continueBody struct {
	io.ReadCloser
	writer *deadlineWriter
	read   bool
}

func (b *continueBody) Read(p []byte) (n int, err error) {
	if b.read {
		return b.ReadCloser.Read(p)
	}
	b.read = true
	b.writer.guard(func() { n, err = b.ReadCloser.Read(p) })
	return n, err
}
