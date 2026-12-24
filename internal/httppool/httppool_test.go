package httppool

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func transportOf(t *testing.T, idle int) *http.Transport {
	t.Helper()
	rt := Transport(idle)
	transport, ok := rt.(*http.Transport)
	require.True(t, ok, "got %T", rt)
	return transport
}

func TestTransportOnlyRaisesIdleConnectionsAndKeepsTheDefaults(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport)
	got := transportOf(t, 32)
	assert.Equal(t, 32, got.MaxIdleConnsPerHost)
	assert.Zero(t, got.MaxConnsPerHost, "connections in use stay unlimited")
	assert.Equal(t, base.MaxIdleConns, got.MaxIdleConns)
	assert.Equal(t, base.IdleConnTimeout, got.IdleConnTimeout)
	assert.Equal(t, base.TLSHandshakeTimeout, got.TLSHandshakeTimeout)
	assert.Equal(t, base.ExpectContinueTimeout, got.ExpectContinueTimeout)
	assert.True(t, got.ForceAttemptHTTP2)
	assert.NotNil(t, got.DialContext)
	assert.Equal(t, reflect.ValueOf(http.ProxyFromEnvironment).Pointer(), reflect.ValueOf(got.Proxy).Pointer())
	assert.Zero(t, base.MaxIdleConnsPerHost, "the default transport is not changed")
}

func TestTransportKeepsTheTotalAtLeastThePerHostNumber(t *testing.T) {
	got := transportOf(t, 500)
	assert.Equal(t, 500, got.MaxIdleConnsPerHost)
	assert.GreaterOrEqual(t, got.MaxIdleConns, 500)
}

func TestTransportNeverLowersTheDefault(t *testing.T) {
	for _, idle := range []int{-1, 0, 1, 2} {
		assert.GreaterOrEqual(t, effectiveIdle(transportOf(t, idle)), http.DefaultMaxIdleConnsPerHost)
	}
}

func effectiveIdle(t *http.Transport) int {
	if t.MaxIdleConnsPerHost == 0 {
		return http.DefaultMaxIdleConnsPerHost
	}
	return t.MaxIdleConnsPerHost
}

func TestTransportReturnsNilWhenTheDefaultWasReplaced(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })
	assert.Nil(t, Transport(32))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportStillSpeaksHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	transport := transportOf(t, 32)
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client := &http.Client{Transport: transport}
	var group sync.WaitGroup
	protos := make(chan int, 8)
	for range cap(protos) {
		group.Add(1)
		go func() {
			defer group.Done()
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
			if !assert.NoError(t, err) {
				return
			}
			response, err := client.Do(request)
			if assert.NoError(t, err) {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				protos <- response.ProtoMajor
			}
		}()
	}
	group.Wait()
	close(protos)
	for proto := range protos {
		assert.Equal(t, 2, proto)
	}
}
