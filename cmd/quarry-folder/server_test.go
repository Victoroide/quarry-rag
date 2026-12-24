package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// mounted is a handler below a path of its own on the shared server.
type mounted struct {
	lock    sync.RWMutex
	handler http.Handler
}

var (
	mounts    sync.Map
	lastMount atomic.Int64
	// sharedServer serves every test of the package, so that the tests reuse its
	// connections. A server for each command uses up the ports of a machine that
	// repeats the tests.
	sharedServer = sync.OnceValue(func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
			found, ok := mounts.Load(name)
			if !ok {
				http.NotFound(w, r)
				return
			}
			m := found.(*mounted)
			m.lock.RLock()
			defer m.lock.RUnlock()
			http.StripPrefix("/"+name, m.handler).ServeHTTP(w, r)
		}))
	})
)

// mount returns an address for a handler. The function that it returns takes the
// address away and waits for the requests that are still open.
func mount(handler http.Handler) (address string, unmount func()) {
	name := strconv.FormatInt(lastMount.Add(1), 10)
	m := &mounted{handler: handler}
	mounts.Store(name, m)
	return sharedServer().URL + "/" + name, func() {
		mounts.Delete(name)
		m.lock.Lock()
		m.handler = http.NotFoundHandler()
		m.lock.Unlock()
	}
}
