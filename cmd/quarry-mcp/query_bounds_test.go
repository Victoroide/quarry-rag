package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryToolMaxChunksSchemaBounds(t *testing.T) {
	cs, _, _ := newArgumentTestServer(t)

	listed, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)

	for _, tool := range listed.Tools {
		if tool.Name != "quarry_query" {
			continue
		}
		encoded, marshalErr := json.Marshal(tool.InputSchema)
		require.NoError(t, marshalErr)

		var schema struct {
			Properties map[string]struct {
				Minimum     *float64 `json:"minimum"`
				Maximum     *float64 `json:"maximum"`
				Description string   `json:"description"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(encoded, &schema))
		require.Contains(t, schema.Properties, "max_chunks")

		prop := schema.Properties["max_chunks"]
		require.NotNil(t, prop.Minimum, "max_chunks schema must declare minimum")
		require.NotNil(t, prop.Maximum, "max_chunks schema must declare maximum")
		assert.Equal(t, float64(0), *prop.Minimum)
		assert.Equal(t, float64(domain.MaxQueryChunks), *prop.Maximum)
		assert.Contains(t, prop.Description, fmt.Sprintf("0 to %d", domain.MaxQueryChunks))
		return
	}
	t.Fatal("quarry_query is not listed")
}

func TestQueryToolMaxChunksBounds(t *testing.T) {
	cs, recorder, _ := newArgumentTestServer(t)

	rejectValues := []string{
		"-1",
		"-1.0",
		"101",
		"1e3",
		"500",
		"9007199254740994.0",
		"18446744073709551616",
	}
	for _, value := range rejectValues {
		t.Run("reject/"+value, func(t *testing.T) {
			recorder.drain()
			raw := json.RawMessage(`{"query":"q","max_chunks":` + value + `}`)
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "quarry_query",
				Arguments: raw,
			})
			require.NoError(t, err)
			require.True(t, result.IsError, "expected max_chunks=%s to fail validation", value)
			require.NotEmpty(t, result.Content)
			text, ok := result.Content[0].(*mcp.TextContent)
			require.True(t, ok, "expected text error content, got %T", result.Content[0])
			assert.Contains(t, text.Text, `validating "arguments"`)
			assert.Contains(t, text.Text, "max_chunks")
			assert.NotContains(t, text.Text, "queryInput")
			assert.Empty(t, recorder.drain(), "rejected max_chunks=%s must not reach upstream", value)
		})
	}

	acceptCases := []struct {
		value    string
		wantBody string
	}{
		{value: "0", wantBody: `{"query":"q"}`},
		{value: "0.0", wantBody: `{"query":"q"}`},
		{value: "-0", wantBody: `{"query":"q"}`},
		{value: "100", wantBody: `{"query":"q","max_chunks":100}`},
		{value: "100.0", wantBody: `{"query":"q","max_chunks":100}`},
		{value: "1e2", wantBody: `{"query":"q","max_chunks":100}`},
	}
	for _, tc := range acceptCases {
		t.Run("accept/"+tc.value, func(t *testing.T) {
			recorder.drain()
			raw := json.RawMessage(`{"query":"q","max_chunks":` + tc.value + `}`)
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "quarry_query",
				Arguments: raw,
			})
			require.NoError(t, err)
			require.False(t, result.IsError, "expected max_chunks=%s to succeed: %v", tc.value, result.Content)
			reqs := recorder.drain()
			require.Len(t, reqs, 1)
			assert.Equal(t, "POST", reqs[0].method)
			assert.Equal(t, "/query", reqs[0].path)
			assert.JSONEq(t, tc.wantBody, reqs[0].body)
		})
	}
}
