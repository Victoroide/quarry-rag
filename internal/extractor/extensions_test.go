package extractor

import (
	"maps"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// The folder program and the MCP server read their extensions from the shared
// list, so the server must take exactly those and refuse none of them.
func TestServerTakesTheSharedExtensions(t *testing.T) {
	require.ElementsMatch(t, domain.UploadExtensions, slices.Collect(maps.Keys(extensionTypes)))
	for other := range otherPresentations {
		require.False(t, domain.IsUploadExtension(other), other)
	}
}
