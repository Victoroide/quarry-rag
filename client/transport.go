package client

import (
	"net/http"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/httppool"
)

const (
	// idleConnectionsPerHost equals the default QUERY_CONCURRENCY of the service.
	idleConnectionsPerHost = 32
	// idleTimeout is below the default HTTP_IDLE_TIMEOUT of the service, 60
	// seconds. If the service closed a connection first, a request sent at that
	// moment would fail, and net/http does not repeat a POST, PATCH or DELETE.
	idleTimeout = 50 * time.Second
)

// defaultTransport serves every client that was not given an HTTP client.
var defaultTransport = &pooledTransport{}

// pooledTransport sends through a copy of http.DefaultTransport that keeps more
// idle connections. Like an http.Client without a transport, it follows a
// program that replaces http.DefaultTransport at any time.
type pooledTransport struct {
	mu   sync.Mutex
	base *http.Transport // the default transport that pool is a copy of
	pool *http.Transport
}

func (t *pooledTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.current().RoundTrip(r)
}

func (t *pooledTransport) current() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.base != base {
		pool, ok := httppool.Transport(idleConnectionsPerHost).(*http.Transport)
		if !ok {
			return http.DefaultTransport
		}
		if pool.IdleConnTimeout == 0 || pool.IdleConnTimeout > idleTimeout {
			pool.IdleConnTimeout = idleTimeout
		}
		if t.pool != nil {
			t.pool.CloseIdleConnections()
		}
		t.base, t.pool = base, pool
	}
	return t.pool
}

// CloseIdleConnections is what http.Client.CloseIdleConnections calls.
func (t *pooledTransport) CloseIdleConnections() {
	if closer, ok := t.current().(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}
