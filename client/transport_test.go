package client

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultTransportClosesIdleConnectionsBeforeTheService(t *testing.T) {
	pool, ok := (&pooledTransport{}).current().(*http.Transport)
	require.True(t, ok)
	assert.Equal(t, idleTimeout, pool.IdleConnTimeout)
	assert.Equal(t, idleConnectionsPerHost, pool.MaxIdleConnsPerHost)
}
