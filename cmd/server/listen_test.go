package main

import (
	"net"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/stretchr/testify/require"
)

func TestListenAPILoopback(t *testing.T) {
	cfg := &config.Config{ServerHost: "127.0.0.1", ServerPort: "0"}
	listener, err := listenAPI(t.Context(), cfg.ListenAddr())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	require.True(t, addr.IP.IsLoopback(), "expected loopback IP, got %s", addr.IP)
	require.True(t, addr.IP.Equal(net.ParseIP("127.0.0.1")), "expected 127.0.0.1, got %s", addr.IP)
}

func TestListenAPIEmptyKeepsUnspecified(t *testing.T) {
	cfg := &config.Config{ServerHost: "", ServerPort: "0"}
	require.Equal(t, ":0", cfg.ListenAddr())

	listener, err := listenAPI(t.Context(), cfg.ListenAddr())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	require.True(t, addr.IP.IsUnspecified(), "expected unspecified IP, got %s", addr.IP)
}

func TestListenAddressIPv6Loopback(t *testing.T) {
	cfg := &config.Config{ServerHost: "::1", ServerPort: "8081"}
	require.Equal(t, "[::1]:8081", cfg.ListenAddr())

	listener, err := listenAPI(t.Context(), (&config.Config{ServerHost: "::1", ServerPort: "0"}).ListenAddr())
	if err != nil {
		t.Skipf("IPv6 loopback is not available: %v", err)
	}
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	require.True(t, addr.IP.Equal(net.IPv6loopback), "expected ::1, got %s", addr.IP)
}

func TestNewAPIServerAddress(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"", ":8081"},
		{"127.0.0.1", "127.0.0.1:8081"},
		{"::1", "[::1]:8081"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			srv := newAPIServer(&config.Config{ServerHost: tc.host, ServerPort: "8081"}, http.NotFoundHandler())
			require.Equal(t, tc.want, srv.Addr)
		})
	}
}

func TestListenAPIUnbindableHostFails(t *testing.T) {
	cfg := &config.Config{ServerHost: "198.51.100.1", ServerPort: "0"}
	listener, err := listenAPI(t.Context(), cfg.ListenAddr())
	if listener != nil {
		_ = listener.Close()
	}
	require.Error(t, err)
}
