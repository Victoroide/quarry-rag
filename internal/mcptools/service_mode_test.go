package mcptools_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	serviceapi "github.com/Victoroide/quarry-rag/internal/api"
	serviceconfig "github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/mcptools"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// This test needs the API, which imports the tools, so it is outside their package.
func TestQueryToolReferenceIsRefusedByAServiceModeDeployment(t *testing.T) {
	emb := embedder.NewFakeEmbedder(8)
	store := memory.NewFakeVectorStore()
	server := httptest.NewServer(serviceapi.NewRouter(&serviceapi.RouterDeps{
		Config:      &serviceconfig.Config{ServiceToken: "token", DocumentSetsEnabled: true},
		VectorStore: store,
		Retriever:   retriever.NewRetriever(store, emb, .7, 2),
	}))
	defer server.Close()
	service, err := client.New(server.URL, client.WithServiceToken("token"), client.WithTimeout(time.Second), client.WithExactMetadataNumbers())
	require.NoError(t, err)
	tools, err := mcptools.New(service, mcptools.Options{Token: "token"})
	require.NoError(t, err)
	clientSide, serverSide := mcp.NewInMemoryTransports()
	ss, err := tools.Connect(t.Context(), serverSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ss.Close()) })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), clientSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_query", Arguments: map[string]any{"query": "Archive?", "document_set_id": "20000000-0000-4000-8000-000000000001"}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "400")
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "document_set_id is not supported")
}
