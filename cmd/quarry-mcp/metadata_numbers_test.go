package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const metadataWithNumbers = `{"order_id":1234567890123456789,"amount":0.12345678901234567891,"price":10.50,"scale":1E5,"list":[12345678901234567890.5],"nested":{"id":9007199254740993}}`

// TestIngestToolsKeepTheDigitsOfMetadataNumbers follows the numbers from the
// arguments of a tool call to the request that the service receives. The
// argument middleware writes a number without a fractional part in its integer
// form, so 1E5 arrives as 100000, which is the same value.
func TestIngestToolsKeepTheDigitsOfMetadataNumbers(t *testing.T) {
	cs, recorder, root := newArgumentTestServer(t)
	for name, arguments := range map[string]map[string]any{
		"quarry_ingest_text": {"content": "hello"},
		"quarry_ingest_file": {"path": filepath.Join(root, "sample.txt")},
	} {
		t.Run(name, func(t *testing.T) {
			recorder.drain()
			arguments["metadata"] = json.RawMessage(metadataWithNumbers)
			_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
			require.NoError(t, err)
			requests := recorder.drain()
			require.Len(t, requests, 1)
			for _, sent := range []string{`"order_id":1234567890123456789`, `"amount":0.12345678901234567891`, `"price":10.50`, `"scale":100000`, `[12345678901234567890.5]`, `"id":9007199254740993`} {
				assert.Contains(t, requests[0].body, sent)
			}
		})
	}
}

func TestIngestToolsRefuseMetadataNumbersOutsideTheFloatRange(t *testing.T) {
	cs, recorder, root := newArgumentTestServer(t)
	for name, arguments := range map[string]map[string]any{
		"quarry_ingest_text": {"content": "hello"},
		"quarry_ingest_file": {"path": filepath.Join(root, "sample.txt")},
	} {
		for _, number := range []string{"1e400", "-1e400", "1e999999999999"} {
			t.Run(name+"/"+number, func(t *testing.T) {
				recorder.drain()
				arguments["metadata"] = json.RawMessage(`{"fine":1,"n":` + number + `}`)
				result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
				if err == nil {
					assert.True(t, result.IsError, toolResultText(result))
				}
				assert.Empty(t, recorder.drain(), "the call never reaches the service")
			})
		}
	}
}

// The metadata argument keeps the schema of a free-form object, so a client
// still sends numbers of any size.
func TestMetadataArgumentIsAFreeFormObject(t *testing.T) {
	cs, _, _ := newArgumentTestServer(t)
	for name, schema := range listedTools(t, cs) {
		if name != "quarry_ingest_text" && name != "quarry_ingest_file" {
			continue
		}
		properties, ok := schema["properties"].(map[string]any)
		require.True(t, ok, name)
		metadata, ok := properties["metadata"].(map[string]any)
		require.True(t, ok, name)
		assert.Equal(t, "object", metadata["type"], name)
		assert.Equal(t, true, metadata["additionalProperties"], name)
	}
}
