package mcptools

import (
	"sync"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServersShareOneCopyOfEachAdjustedSchema(t *testing.T) {
	for name, build := range map[string]func() (*jsonschema.Schema, error){
		"list": listSchema, "delete": deleteSchema, "query": querySchema, "update": updateSchema,
	} {
		first, err := build()
		require.NoError(t, err)
		second, err := build()
		require.NoError(t, err)
		assert.Same(t, first, second, name)
	}
}

// TestServersCanBeBuiltAtTheSameTime needs the race detector to see a server
// that changes a shared schema.
func TestServersCanBeBuiltAtTheSameTime(t *testing.T) {
	cfg := config{baseURL: "http://127.0.0.1:1", timeout: time.Second}
	list := func() []*mcp.Tool {
		listed, err := connectServer(t, cfg).ListTools(t.Context(), nil)
		require.NoError(t, err)
		return listed.Tools
	}
	want := list()
	require.Len(t, want, 6)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := newServer(cfg)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, want, list(), "a later server lists the same schemas")
}
