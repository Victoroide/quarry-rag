package middleware

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	deadlineWrite = 200 * time.Millisecond
	deadlineWork  = 2 * deadlineWrite
)

// deadlineRoutes serves:
//
//	/slow   work longer than the write timeout, then a short response
//	/stall  one flushed byte, a pause longer than the write timeout, then more
//	/flush  a flush with no data, the pause, then a write
//	/own    the handler's own short deadline before the pause, then a write
//	/long   the handler's own long deadline, then a short response
//	/early  an informational header, the work, then a short response
//	/read   the whole body, then a short response
func deadlineRoutes(errs chan<- error) http.Handler {
	report := func(err error) {
		if errs != nil {
			errs <- err
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		switch r.URL.Path {
		case "/slow":
			time.Sleep(deadlineWork)
			_, err := io.WriteString(w, "done")
			report(err)
		case "/stall":
			_, _ = io.WriteString(w, "a")
			_ = controller.Flush()
			time.Sleep(deadlineWork)
			_, _ = io.WriteString(w, strings.Repeat("b", 64<<10))
			report(controller.Flush())
		case "/flush":
			_ = controller.Flush()
			time.Sleep(deadlineWork)
			_, _ = io.WriteString(w, strings.Repeat("b", 64<<10))
			report(controller.Flush())
		case "/own":
			_ = controller.SetWriteDeadline(time.Now().Add(deadlineWrite / 2))
			time.Sleep(deadlineWork)
			_, _ = io.WriteString(w, strings.Repeat("b", 64<<10))
			report(controller.Flush())
		case "/long":
			_ = controller.SetWriteDeadline(time.Now().Add(time.Minute))
			_, err := io.WriteString(w, "done")
			report(err)
		case "/early":
			w.Header().Set("Link", "</style.css>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			time.Sleep(deadlineWork)
			_, err := io.WriteString(w, "done")
			report(err)
		case "/read":
			if _, err := io.ReadAll(r.Body); err != nil {
				report(err)
				return
			}
			_, err := io.WriteString(w, "done")
			report(err)
		}
	})
}

func deadlineServer(t *testing.T, h http.Handler, http2 bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.WriteTimeout = deadlineWrite
	if http2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv
}

type deadlineResult struct {
	reused bool
	proto  string
	body   string
	err    error
}

// deadlinePost sends a POST, which the transport never retries.
func deadlinePost(client *http.Client, url string) deadlineResult {
	var result deadlineResult
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { result.reused = info.Reused }}
	req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodPost, url, http.NoBody)
	resp, err := client.Do(req)
	if err != nil {
		result.err = err
		return result
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	result.proto, result.body, result.err = resp.Proto, string(body), err
	return result
}

func TestResponseDeadlineStartsWithTheResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		wrap      bool
		delivered bool
	}{"with ResponseDeadline": {true, true}, "server write timeout alone": {false, false}} {
		t.Run(name, func(t *testing.T) {
			h := deadlineRoutes(nil)
			if tc.wrap {
				h = ResponseDeadline(h)
			}
			srv := deadlineServer(t, h, false)
			got := deadlinePost(srv.Client(), srv.URL+"/slow")
			if tc.delivered {
				require.NoError(t, got.err)
				require.Equal(t, "done", got.body)
			} else {
				require.Error(t, got.err, "work longer than the write timeout loses the response")
			}
		})
	}
}

func TestResponseDeadlineStopsAStalledResponse(t *testing.T) {
	for _, path := range []string{"/stall", "/flush", "/own"} {
		t.Run(path, func(t *testing.T) {
			errs := make(chan error, 1)
			srv := deadlineServer(t, ResponseDeadline(deadlineRoutes(errs)), false)
			got := deadlinePost(srv.Client(), srv.URL+path)
			require.Error(t, got.err)
			require.ErrorIs(t, <-errs, os.ErrDeadlineExceeded)
		})
	}
}

func TestResponseDeadlineStopsAClientThatDoesNotRead(t *testing.T) {
	for name, size := range map[string]int{"small response": 200, "large response": 64 << 20} {
		t.Run(name, func(t *testing.T) {
			type outcome struct {
				afterFirstWrite time.Duration
				err             error
			}
			done := make(chan outcome, 1)
			srv := deadlineServer(t, ResponseDeadline(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(deadlineWork)
				start := time.Now()
				chunk := []byte(strings.Repeat("x", min(size, 32<<10)))
				var err error
				for written := 0; written < size && err == nil; written += len(chunk) {
					if _, err = w.Write(chunk[:min(len(chunk), size-written)]); err == nil {
						err = http.NewResponseController(w).Flush()
					}
				}
				done <- outcome{time.Since(start), err}
			})), false)
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			_, err = conn.Write([]byte("GET /download HTTP/1.1\r\nHost: test\r\n\r\n"))
			require.NoError(t, err)
			got := <-done
			if size == 200 {
				require.NoError(t, got.err, "a response that fits the socket buffers is written")
				return
			}
			require.ErrorIs(t, got.err, os.ErrDeadlineExceeded)
			require.GreaterOrEqual(t, got.afterFirstWrite, deadlineWrite-20*time.Millisecond)
			require.Less(t, got.afterFirstWrite, deadlineWrite+2*time.Second)
		})
	}
}

func TestResponseDeadlineIsSetForEachRequest(t *testing.T) {
	srv := deadlineServer(t, ResponseDeadline(deadlineRoutes(nil)), false)
	client := srv.Client()
	for i, step := range []struct {
		path      string
		delivered bool
	}{{"/long", true}, {"/stall", false}, {"/slow", true}, {"/slow", true}, {"/stall", false}} {
		got := deadlinePost(client, srv.URL+step.path)
		if step.delivered {
			require.NoError(t, got.err, step.path)
		} else {
			require.Error(t, got.err, step.path)
		}
		// Each request after the first reuses the connection unless the one
		// before it failed.
		if i == 1 || i == 3 || i == 4 {
			require.True(t, got.reused, "request %d %s", i, step.path)
		}
	}
}

func TestResponseDeadlineOverHTTP2(t *testing.T) {
	plain := deadlineServer(t, deadlineRoutes(nil), true)
	got := deadlinePost(plain.Client(), plain.URL+"/slow")
	require.Error(t, got.err, "without the middleware the stream is reset")

	srv := deadlineServer(t, ResponseDeadline(deadlineRoutes(nil)), true)
	client := srv.Client()
	got = deadlinePost(client, srv.URL+"/slow")
	require.NoError(t, got.err)
	require.Equal(t, "HTTP/2.0", got.proto)
	var wg sync.WaitGroup
	paths := []string{"/slow", "/stall"}
	results := make([]deadlineResult, len(paths))
	for i, path := range paths {
		wg.Go(func() { results[i] = deadlinePost(client, srv.URL+path) })
	}
	wg.Wait()
	require.NoError(t, results[0].err, "one stream's deadline does not reach another")
	require.True(t, results[0].reused)
	require.Error(t, results[1].err)
}

func TestResponseDeadlineNeedsAServerWriteTimeout(t *testing.T) {
	var seen http.ResponseWriter
	h := ResponseDeadline(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { seen = w }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	require.Same(t, rec, seen)

	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	_, wrapped := seen.(*deadlineWriter)
	require.False(t, wrapped, "a server without a write timeout keeps its writer")
}

func TestResponseDeadlineDuringShutdown(t *testing.T) {
	for name, tc := range map[string]struct {
		wrap      bool
		delivered bool
	}{"with ResponseDeadline": {true, true}, "server write timeout alone": {false, false}} {
		t.Run(name, func(t *testing.T) {
			h := deadlineRoutes(nil)
			if tc.wrap {
				h = ResponseDeadline(h)
			}
			started := make(chan struct{})
			entry := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				h.ServeHTTP(w, r)
			})
			srv := &http.Server{Handler: entry, WriteTimeout: deadlineWrite, ReadHeaderTimeout: time.Second}
			ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			served := make(chan error, 1)
			go func() { served <- srv.Serve(ln) }()
			result := make(chan deadlineResult, 1)
			go func() { result <- deadlinePost(&http.Client{}, "http://"+ln.Addr().String()+"/slow") }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the request did not reach the handler")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, srv.Shutdown(ctx), "shutdown waits for the request")
			require.True(t, errors.Is(<-served, http.ErrServerClosed))
			got := <-result
			if tc.delivered {
				require.NoError(t, got.err)
			} else {
				require.Error(t, got.err)
			}
		})
	}
}

func TestResponseDeadlineAllowsWorkAfterWritesBeforeTheResponse(t *testing.T) {
	t.Run("100 Continue, then a slow body", func(t *testing.T) {
		srv := deadlineServer(t, ResponseDeadline(deadlineRoutes(nil)), false)
		transport := srv.Client().Transport.(*http.Transport).Clone()
		transport.ExpectContinueTimeout = 5 * time.Second
		client := &http.Client{Transport: transport}
		defer client.CloseIdleConnections()
		body := strings.Repeat("x", 1024)
		pr, pw := io.Pipe()
		go func() {
			_, _ = io.WriteString(pw, body[:512])
			time.Sleep(deadlineWork)
			_, _ = io.WriteString(pw, body[512:])
			_ = pw.Close()
		}()
		var continued bool
		trace := &httptrace.ClientTrace{Got100Continue: func() { continued = true }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodPost, srv.URL+"/read", pr)
		require.NoError(t, err)
		req.ContentLength = int64(len(body))
		req.Header.Set("Expect", "100-continue")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, "done", string(got))
		require.True(t, continued, "the server sent 100 Continue")
	})
	t.Run("informational header, then work", func(t *testing.T) {
		srv := deadlineServer(t, ResponseDeadline(deadlineRoutes(nil)), false)
		got := deadlinePost(srv.Client(), srv.URL+"/early")
		require.NoError(t, got.err)
		require.Equal(t, "done", got.body)
	})
}

// deadlineSpy is a response writer that records, at each event, whether a
// write deadline of at most one write timeout is set.
type deadlineSpy struct {
	header   http.Header
	deadline time.Time
	events   []string
}

func (s *deadlineSpy) Header() http.Header { return s.header }

func (s *deadlineSpy) WriteHeader(code int) { s.note(fmt.Sprintf("header %d", code)) }

func (s *deadlineSpy) Write(p []byte) (int, error) {
	s.note("write")
	return len(p), nil
}

func (s *deadlineSpy) SetWriteDeadline(deadline time.Time) error {
	s.deadline = deadline
	return nil
}

func (s *deadlineSpy) note(event string) {
	state := "open"
	if left := time.Until(s.deadline); !s.deadline.IsZero() {
		state = "bounded"
		if left <= 0 || left > time.Minute {
			state = "wrong " + left.String()
		}
	}
	s.events = append(s.events, event+": "+state)
}

// spyBody returns one byte per read and records each read. during, if set, runs
// before a read returns.
type spyBody struct {
	spy    *deadlineSpy
	during func()
}

func (b spyBody) Read(p []byte) (int, error) {
	b.spy.note("read")
	if b.during != nil {
		b.during()
	}
	p[0] = 'x'
	return 1, nil
}

func (spyBody) Close() error { return nil }

// spyContext carries the server a request reaches its handler with.
func spyContext(t *testing.T) context.Context {
	t.Helper()
	return context.WithValue(t.Context(), http.ServerContextKey, &http.Server{ReadHeaderTimeout: time.Second, WriteTimeout: time.Minute})
}

func TestResponseDeadlineBoundsWritesBeforeTheResponse(t *testing.T) {
	guarded := []string{"handler: open", "read: bounded", "after first read: open", "read: open"}
	open := []string{"handler: open", "read: open", "after first read: open", "read: open"}
	response := []string{"header 103: bounded", "after 103: open", "header 200: bounded", "write: bounded"}
	for name, tc := range map[string]struct {
		expect     []string
		protoMajor int
		want       []string
	}{
		"100-continue":             {[]string{"100-continue"}, 1, slices.Concat(guarded, response)},
		"any case, before a comma": {[]string{"100-Continue, foo"}, 1, slices.Concat(guarded, response)},
		"any case, after a comma":  {[]string{"foo, 100-Continue"}, 1, slices.Concat(guarded, response)},
		"before a space":           {[]string{"100-continue x"}, 1, slices.Concat(guarded, response)},
		"after a space":            {[]string{"x 100-continue"}, 1, slices.Concat(guarded, response)},
		"before a tab":             {[]string{"100-continue\tx"}, 1, slices.Concat(guarded, response)},
		"after a tab":              {[]string{"x\t100-continue"}, 1, slices.Concat(guarded, response)},
		"first of several fields":  {[]string{"100-continue", "x"}, 1, slices.Concat(guarded, response)},
		"empty first field":        {[]string{"", "100-continue"}, 1, slices.Concat(open, response)},
		"no Expect":                {nil, 1, slices.Concat(open, response)},
		"HTTP/2, where the server sends 100 Continue": {[]string{"100-continue"}, 2, slices.Concat(open, response)},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &deadlineSpy{header: http.Header{}}
			ctx := spyContext(t)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", spyBody{spy: spy})
			req.ProtoMajor = tc.protoMajor
			for _, value := range tc.expect {
				req.Header.Add("Expect", value)
			}
			spy.deadline = time.Now().Add(time.Hour)
			ResponseDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				spy.note("handler")
				buf := make([]byte, 1)
				_, _ = r.Body.Read(buf)
				spy.note("after first read")
				_, _ = r.Body.Read(buf)
				w.WriteHeader(http.StatusEarlyHints)
				spy.note("after 103")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("done"))
			})).ServeHTTP(spy, req)
			require.Equal(t, tc.want, spy.events)
		})
	}
}

func TestResponseDeadlineStaysWhenTheResponseStartsDuringTheFirstRead(t *testing.T) {
	spy := &deadlineSpy{header: http.Header{}}
	var writer http.ResponseWriter
	body := spyBody{spy: spy, during: func() { writer.WriteHeader(http.StatusOK) }}
	req := httptest.NewRequestWithContext(spyContext(t), http.MethodPost, "/", body)
	req.Header.Set("Expect", "100-continue")
	ResponseDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer = w
		_, _ = r.Body.Read(make([]byte, 1))
		spy.note("after first read")
		_, _ = w.Write([]byte("done"))
	})).ServeHTTP(spy, req)
	require.Equal(t, []string{"read: bounded", "header 200: bounded", "after first read: bounded", "write: bounded"}, spy.events)
}

// pipeListener serves in-memory connections, which have no socket buffer: a
// write waits until the other side reads or the deadline passes.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (*pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// pipeRequest serves h with a write timeout, sends it a POST with a one-byte
// body and the Expect fields, and returns the client side of the connection.
func pipeRequest(t *testing.T, h http.Handler, expect ...string) net.Conn {
	t.Helper()
	listener := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: h, WriteTimeout: deadlineWrite, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
	})
	listener.conns <- server
	var request strings.Builder
	request.WriteString("POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 1\r\n")
	for _, value := range expect {
		request.WriteString("Expect: " + value + "\r\n")
	}
	request.WriteString("\r\nx")
	go func() { _, _ = io.WriteString(client, request.String()) }()
	return client
}

// The client sends its request and never reads, so the first write to it ends
// only at the deadline.
func TestResponseDeadlineBoundsTheFirstWriteToAClientThatNeverReads(t *testing.T) {
	type outcome struct {
		elapsed time.Duration
		err     error
	}
	run := func(t *testing.T, act func(http.ResponseWriter, *http.Request) error, expect ...string) outcome {
		t.Helper()
		done := make(chan outcome, 1)
		pipeRequest(t, ResponseDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			err := act(w, r)
			done <- outcome{time.Since(start), err}
		})), expect...)
		select {
		case got := <-done:
			require.GreaterOrEqual(t, got.elapsed, deadlineWrite-20*time.Millisecond)
			require.Less(t, got.elapsed, deadlineWrite+2*time.Second)
			return got
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the write to the client has no time limit")
			return outcome{}
		}
	}
	for _, expect := range [][]string{
		{"100-continue"},
		{"100-Continue, foo"},
		{"foo,100-continue"},
		{"100-continue x"},
		{"x 100-continue"},
		{"100-continue\tx"},
		{"x\t100-continue"},
		{"100-continue", "x"},
	} {
		t.Run("100 Continue for "+strconv.Quote(strings.Join(expect, "|")), func(t *testing.T) {
			t.Parallel()
			run(t, func(_ http.ResponseWriter, r *http.Request) error {
				_, err := r.Body.Read(make([]byte, 1))
				return err
			}, expect...)
		})
	}
	t.Run("response written without a header call or a flush", func(t *testing.T) {
		t.Parallel()
		got := run(t, func(w http.ResponseWriter, _ *http.Request) error {
			_, err := w.Write(make([]byte, 64<<10))
			return err
		})
		require.ErrorIs(t, got.err, os.ErrDeadlineExceeded)
	})
}

// ResponseDeadline relies on net/http refusing every other Expect header.
func TestServerRefusesAnExpectHeaderWithout100Continue(t *testing.T) {
	for _, expect := range []string{"x", "100-continued", "x100-continue", "100-continue;x"} {
		t.Run(expect, func(t *testing.T) {
			var reached atomic.Bool
			client := pipeRequest(t, ResponseDeadline(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				reached.Store(true)
			})), expect)
			resp, err := http.ReadResponse(bufio.NewReader(client), nil)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusExpectationFailed, resp.StatusCode)
			require.False(t, reached.Load(), "the handler does not run")
		})
	}
}

func TestResponseDeadlineBoundsTheResponseOfAHandlerThatWritesNothing(t *testing.T) {
	spy := &deadlineSpy{header: http.Header{}}
	ctx := spyContext(t)
	ResponseDeadline(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		spy.note("handler")
	})).ServeHTTP(spy, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody))
	spy.note("after handler")
	require.Equal(t, []string{"handler: open", "after handler: bounded"}, spy.events, "net/http writes the empty response after the handler returns")
}
