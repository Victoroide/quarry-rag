package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxExactInteger is the largest magnitude below which every integer has an
// exact float64 representation.
const maxExactInteger = 1 << 53

// fractionalArgumentMessage is the whole answer to a fractional value for the
// integer argument name.
func fractionalArgumentMessage(name string) string {
	return `validating "arguments": validating root: validating /properties/` + name + `: type: value has a fractional part, want "integer"`
}

// assertNoGoTypeNames fails when a tool result exposes Go decoding details.
func assertNoGoTypeNames(t *testing.T, text string) {
	t.Helper()
	assert.NotContains(t, text, "main.")
	assert.NotContains(t, text, "mcptools.")
	assert.NotContains(t, text, "Go struct")
	assert.NotContains(t, text, "of type int")
	assert.NotContains(t, text, "cannot unmarshal")
}

func TestToolIntegerArgumentsRejectFractions(t *testing.T) {
	cs, recorder, _ := newArgumentTestServer(t)

	cases := []struct {
		tool     string
		argument string
		base     string
		values   []string
	}{
		{
			tool: "quarry_query", argument: "max_chunks", base: `"query":"q"`,
			values: []string{
				"99.99999999999999999999", "100.00000000000000001", "1e-400", "-1e-400",
				"0.00000000000000000001", "2.5", "15e-1", "1.000000000000000000000000001e26",
				"1e-99999999999999999999", "-1e-99999999999999999999",
			},
		},
		{
			tool: "quarry_list_documents", argument: "limit", base: ``,
			values: []string{
				"0.99999999999999999999", "1.00000000000000000001", "1e-400", "2.5",
				"15e-1", "1.000000000000000000000000000001e29", "1e-99999999999999999999",
			},
		},
	}
	for _, tc := range cases {
		want := fractionalArgumentMessage(tc.argument)
		require.Equal(t,
			fmt.Sprintf(`validating "arguments": validating root: validating /properties/%s: type: value has a fractional part, want "integer"`, tc.argument),
			want)
		for _, value := range tc.values {
			t.Run(tc.tool+"/"+value, func(t *testing.T) {
				recorder.drain()
				fields := tc.base
				if fields != "" {
					fields += ","
				}
				raw := json.RawMessage(`{` + fields + `"` + tc.argument + `":` + value + `}`)
				result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: raw})
				require.NoError(t, err)
				require.True(t, result.IsError, "expected %s=%s to be rejected", tc.argument, value)
				text := toolResultText(result)
				assert.Equal(t, want, text)
				assertNoGoTypeNames(t, text)
				assert.Empty(t, recorder.drain(), "a rejected value must not reach the service")
			})
		}
	}

	t.Run("non-numeric values keep the schema message", func(t *testing.T) {
		for _, value := range []string{`"2.5"`, `null`, `true`, `{"x":2.5}`, `[2.5]`} {
			recorder.drain()
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "quarry_list_documents",
				Arguments: json.RawMessage(`{"limit":` + value + `}`),
			})
			require.NoError(t, err)
			require.True(t, result.IsError, "limit=%s", value)
			text := toolResultText(result)
			assert.NotEqual(t, fractionalArgumentMessage("limit"), text, "limit=%s", value)
			assert.Contains(t, text, `validating "arguments"`)
			assertNoGoTypeNames(t, text)
			assert.Empty(t, recorder.drain())
		}
	})

	t.Run("very long fraction text", func(t *testing.T) {
		recorder.drain()
		long := "100." + strings.Repeat("0", 64<<10) + "1"
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "quarry_query",
			Arguments: json.RawMessage(`{"query":"q","max_chunks":` + long + `}`),
		})
		require.NoError(t, err)
		require.True(t, result.IsError)
		text := toolResultText(result)
		assert.Less(t, len(text), 200)
		assert.Equal(t, fractionalArgumentMessage("max_chunks"), text)
		assert.Empty(t, recorder.drain())
	})

	t.Run("session stays usable", func(t *testing.T) {
		recorder.drain()
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "quarry_query",
			Arguments: json.RawMessage(`{"query":"q","max_chunks":100.0}`),
		})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		require.Len(t, recorder.drain(), 1)
	})
}

func TestToolIntegerArgumentsDuplicateKeys(t *testing.T) {
	cs, recorder, _ := newArgumentTestServer(t)

	t.Run("fraction first then integer", func(t *testing.T) {
		recorder.drain()
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "quarry_query",
			Arguments: json.RawMessage(`{"query":"q","max_chunks":1.00000000000000001,"max_chunks":2}`),
		})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		reqs := recorder.drain()
		require.Len(t, reqs, 1)
		assert.JSONEq(t, `{"query":"q","max_chunks":2}`, reqs[0].body)
	})

	t.Run("integer first then fraction", func(t *testing.T) {
		recorder.drain()
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "quarry_query",
			Arguments: json.RawMessage(`{"query":"q","max_chunks":2,"max_chunks":1.00000000000000001}`),
		})
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.Equal(t, fractionalArgumentMessage("max_chunks"), toolResultText(result))
		assert.Empty(t, recorder.drain())
	})
}

func TestToolIntegerArgumentsIgnoreFreeFormNumbers(t *testing.T) {
	cs, recorder, root := newArgumentTestServer(t)

	for name, arguments := range map[string]map[string]any{
		"quarry_ingest_text": {"content": "hello"},
		"quarry_ingest_file": {"path": root + "/sample.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder.drain()
			arguments["metadata"] = json.RawMessage(`{"ratio":100.00000000000000001,"tiny":1e-400,"nested":[2.5]}`)
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
			require.NoError(t, err)
			assert.NotEqual(t, fractionalArgumentMessage("metadata"), toolResultText(result))
			assert.Len(t, recorder.drain(), 1, "the call reaches the service")
		})
	}
}

// listedTools returns each listed tool's input schema as a generic map.
func listedTools(t *testing.T, cs *mcp.ClientSession) map[string]map[string]any {
	t.Helper()
	listed, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	schemas := make(map[string]map[string]any, len(listed.Tools))
	for _, tool := range listed.Tools {
		encoded, marshalErr := json.Marshal(tool.InputSchema)
		require.NoError(t, marshalErr)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(encoded, &schema))
		schemas[tool.Name] = schema
	}
	return schemas
}

// TestToolIntegerArgumentsGuardEveryListedInteger fails when a tool gains an
// integer argument that the middleware does not check.
func TestToolIntegerArgumentsGuardEveryListedInteger(t *testing.T) {
	cs, recorder, root := newArgumentTestServer(t)

	minimalArgs := map[string]map[string]any{
		"quarry_list_documents":  {},
		"quarry_query":           {"query": "q"},
		"quarry_get_document":    {"document_id": mcpDeleteID},
		"quarry_delete_document": {"document_id": mcpDeleteID},
		"quarry_update_document": {"document_id": mcpDeleteID, "remove_metadata": []string{"draft"}},
		"quarry_ingest_text":     {"content": "hello"},
		"quarry_ingest_file":     {"path": root + "/sample.txt"},
	}
	for tool, schema := range listedTools(t, cs) {
		for _, prop := range findIntegerProperties(schema) {
			key := tool + "." + strings.Join(prop.path, ".")
			t.Run(key, func(t *testing.T) {
				base, ok := minimalArgs[tool]
				require.True(t, ok, "add minimal arguments for %s", tool)
				require.Len(t, prop.path, 1, "%s: only top-level integer arguments are checked, record or flatten %s", tool, key)
				value := "2.00000000000000000001"
				if prop.hasMin {
					value = fmt.Sprintf("%d.00000000000000000001", int(math.Ceil(prop.minimum)))
				}
				recorder.drain()
				raw := buildArgumentsJSON(t, base, prop.path, json.RawMessage(value))
				result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: raw})
				require.NoError(t, err)
				require.True(t, result.IsError)
				assert.Equal(t, fractionalArgumentMessage(prop.path[0]), toolResultText(result))
				assert.Empty(t, recorder.drain())
			})
		}
	}
}

// TestIntegerArgumentsDeclareBounds fails when an integer argument has no
// bounds within the range float64 holds exactly. Without bounds an integral
// value beyond the Go int range would reach the decoder and expose Go type
// names.
func TestIntegerArgumentsDeclareBounds(t *testing.T) {
	cs, _, _ := newArgumentTestServer(t)

	for tool, schema := range listedTools(t, cs) {
		props, _ := schema["properties"].(map[string]any)
		for _, prop := range findIntegerProperties(schema) {
			key := tool + "." + strings.Join(prop.path, ".")
			t.Run(key, func(t *testing.T) {
				require.Len(t, prop.path, 1)
				node, _ := props[prop.path[0]].(map[string]any)
				minimum, hasMin := node["minimum"].(float64)
				maximum, hasMax := node["maximum"].(float64)
				require.True(t, hasMin && hasMax, "%s must declare minimum and maximum", key)
				assert.GreaterOrEqual(t, minimum, -float64(maxExactInteger))
				assert.LessOrEqual(t, maximum, float64(maxExactInteger))
			})
		}
	}
}
