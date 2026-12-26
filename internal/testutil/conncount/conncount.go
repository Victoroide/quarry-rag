// Package conncount provides an HTTP/1.1 test server that counts the
// connections it accepts, to check that a client reuses them.
package conncount

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Exactly runs a test that counts connections exactly. net/http closes a
// connection when it does not see the end of the write of a request within 50
// ms of the answer (maxWriteWaitBeforeConnReuse in net/http/transport.go), so
// a goroutine that stalls on a loaded machine costs connections that no client
// can keep. In a synctest bubble that wait cannot end early: time stands still
// while a goroutine can run or waits for the network. f creates the server and
// the client, and closes the server before it returns. It must not wait for time
// to pass, as assert.Eventually does: with the server open that never ends.
func Exactly(t *testing.T, f func(*testing.T)) {
	t.Helper()
	synctest.Test(t, f)
}

// Server is a plain-HTTP test server with connection counters.
type Server struct {
	*httptest.Server
	opened atomic.Int64
	open   atomic.Int64
}

// New starts a server that answers with h and counts its connections.
// The caller closes it with Close.
func New(h http.Handler) *Server { return start(h, false) }

// NewTLS is New for a server that speaks TLS over HTTP/1.1, whose client
// configuration trusts it through Client.
func NewTLS(h http.Handler) *Server { return start(h, true) }

func start(h http.Handler, secure bool) *Server {
	s := &Server{}
	s.Server = httptest.NewUnstartedServer(h)
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			s.opened.Add(1)
			s.open.Add(1)
		case http.StateClosed, http.StateHijacked:
			s.open.Add(-1)
		}
	}
	if secure {
		s.StartTLS()
	} else {
		s.Start()
	}
	return s
}

// Together holds the first n requests until all n have arrived, so that n
// connections are open before one of them is used again. The number of
// connections then does not depend on the speed of the machine.
func Together(n int, h http.Handler) http.Handler {
	var arrived atomic.Int64
	all := make(chan struct{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch count := arrived.Add(1); {
		case count == int64(n):
			close(all)
		case count < int64(n):
			select {
			case <-all:
			case <-r.Context().Done():
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// Opened returns the number of connections accepted so far.
func (s *Server) Opened() int { return int(s.opened.Load()) }

// Open returns the number of connections that are still open.
func (s *Server) Open() int { return int(s.open.Load()) }
