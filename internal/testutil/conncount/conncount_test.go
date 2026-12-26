package conncount

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalledConn reports the end of the fifth write late, as a loaded machine does.
type stalledConn struct {
	net.Conn
	writes atomic.Int64
	stall  func()
}

func (c *stalledConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if c.writes.Add(1) == 5 {
		c.stall()
	}
	return n, err
}

// openedWithAStall returns the connections that ten requests open, one after
// the other, when the end of one write is reported late.
func openedWithAStall(t *testing.T, stall func(*Server)) int {
	t.Helper()
	server := New(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer server.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		return &stalledConn{Conn: conn, stall: func() { stall(server) }}, err
	}}
	for range 10 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
	return server.Opened()
}

func TestExactlyKeepsAConnectionWhoseWriteEndsLate(t *testing.T) {
	// Without the bubble the client gives the connection up and opens another.
	assert.Greater(t, openedWithAStall(t, func(server *Server) {
		for deadline := time.Now().Add(10 * time.Second); server.Opened() < 2 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
	}), 1)

	// Channels made outside the bubble, so that the stall takes real time.
	begin, end := make(chan struct{}), make(chan struct{})
	go func() {
		<-begin
		time.Sleep(150 * time.Millisecond)
		close(end)
	}()
	Exactly(t, func(t *testing.T) {
		assert.Equal(t, 1, openedWithAStall(t, func(*Server) { close(begin); <-end }))
	})
}
