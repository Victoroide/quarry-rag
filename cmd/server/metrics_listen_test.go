package main

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetricsListenFailureNamesTheSetting(t *testing.T) {
	held, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	listener, err := listenMetrics(t.Context(), held.Addr().String())
	if listener != nil {
		_ = listener.Close()
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "METRICS_ADDR")
	require.NotContains(t, err.Error(), held.Addr().String(), "the message must not repeat the configured address")
}

func TestListenFailureDoesNotRepeatTheHost(t *testing.T) {
	const host = "quarry-value-marker.invalid"
	_, err := listenMetrics(t.Context(), host+":9090")
	require.ErrorContains(t, err, "METRICS_ADDR")
	require.NotContains(t, err.Error(), host)
	_, err = listenAPI(t.Context(), host+":8081")
	require.ErrorContains(t, err, "SERVER_HOST")
	require.NotContains(t, err.Error(), host)
}

func TestMetricsListenOpensTheAddress(t *testing.T) {
	listener, err := listenMetrics(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, listener.Close())
}
