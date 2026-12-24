// Package httppool builds the transport of the outgoing HTTP clients.
//
// Go's default transport keeps two idle connections for each host, so a
// program that sends requests from more callers at once opens a new connection
// for every request beyond the second and closes it afterwards. Transport keeps
// everything else the default transport gives and raises only that number.
package httppool

import "net/http"

// Transport returns a copy of the default transport that keeps up to
// idlePerHost idle connections for each host. It keeps the proxy from the
// environment, the timeouts of the dial and of the handshake, HTTP/2 and the
// idle timeout of the default transport, and does not limit the connections
// that are in use.
//
// Callers pass the number of requests that their settings let run at once, so
// that every connection of a busy moment is kept for the next one.
//
// When the program has replaced the default transport with another
// implementation, Transport returns nil and the client keeps using it.
func Transport(idlePerHost int) http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil
	}
	t := base.Clone()
	if idlePerHost > t.MaxIdleConnsPerHost && idlePerHost > http.DefaultMaxIdleConnsPerHost {
		t.MaxIdleConnsPerHost = idlePerHost
	}
	// The total across hosts must not be lower than the number kept for one.
	if t.MaxIdleConns != 0 && t.MaxIdleConns < t.MaxIdleConnsPerHost {
		t.MaxIdleConns = t.MaxIdleConnsPerHost
	}
	return t
}
