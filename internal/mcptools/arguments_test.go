package mcptools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalIntegers(t *testing.T) {
	rewrittenCases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "decimal zero fraction", input: `{"limit":2.0}`, want: `{"limit":2}`},
		{name: "exponent zero", input: `{"limit":2e0}`, want: `{"limit":2}`},
		{name: "negative exponent integral", input: `{"limit":20E-1}`, want: `{"limit":2}`},
		{name: "negative zero decimal", input: `{"limit":-0.0}`, want: `{"limit":0}`},
		{name: "negative decimal", input: `{"limit":-3.0}`, want: `{"limit":-3}`},
		{name: "positive exponent integral", input: `{"limit":1.5e1}`, want: `{"limit":15}`},
		{name: "max exact integer minus one", input: `{"limit":9007199254740991.0}`, want: `{"limit":9007199254740991}`},
		{name: "zero with huge exponent", input: `{"limit":0e1000000000}`, want: `{"limit":0}`},
		{name: "zero with exponent beyond int64", input: `{"limit":0.0e99999999999999999999}`, want: `{"limit":0}`},
		{
			name:  "nested objects and arrays",
			input: `{"outer":{"inner":[1.0,2.5,{"n":3e0,"neg":-40E-1}],"keep":"2.0","flag":true,"empty":null}}`,
			want:  `{"outer":{"empty":null,"flag":true,"inner":[1,2.5,{"n":3,"neg":-4}],"keep":"2.0"}}`,
		},
	}

	for _, tc := range rewrittenCases {
		t.Run("rewritten/"+tc.name, func(t *testing.T) {
			value, ok := decodeArguments(json.RawMessage(tc.input))
			require.True(t, ok)
			got, changed := canonicalIntegers(value)
			require.True(t, changed, "expected %s to be rewritten", tc.input)
			assert.JSONEq(t, tc.want, string(got))
			assert.Equal(t, tc.want, string(got))
		})
	}

	unchangedCases := []struct {
		name  string
		input string
	}{
		{name: "plain integer", input: `{"limit": 2}`},
		{name: "negative zero integer", input: `{"limit": -0}`},
		{name: "non-integral float", input: `{"limit": 2.5}`},
		{name: "overflow float", input: `{"limit": 1e400}`},
		{name: "huge exponent", input: `{"limit": 1e1000000000}`},
		{name: "underflow beyond int64 exponent", input: `{"limit":1e-99999999999999999999}`},
		{name: "above 2^53 boundary", input: `{"limit": 9007199254740993.0}`},
		{name: "at 2^53 boundary", input: `{"limit": 9007199254740992.0}`},
		{name: "fractional above 2^52", input: `{"limit": 4503599627370496.5}`},
		{name: "string number", input: `{"limit": "2.0"}`},
		{name: "boolean", input: `{"flag": true}`},
		{name: "null", input: `null`},
		{name: "malformed json", input: `{"limit":`},
		{name: "trailing garbage", input: `{"limit":2.0} trailing`},
	}

	for _, tc := range unchangedCases {
		t.Run("unchanged/"+tc.name, func(t *testing.T) {
			value, ok := decodeArguments(json.RawMessage(tc.input))
			if !ok {
				return // malformed or trailing input is left to the SDK
			}
			got, changed := canonicalIntegers(value)
			assert.False(t, changed, "expected %s to remain unchanged", tc.input)
			assert.Nil(t, got)
		})
	}
}

func TestIsIntegralDecimal(t *testing.T) {
	cases := []struct {
		input string
		want  bool
	}{
		{"0", true}, {"-0", true}, {"2", true}, {"-3", true},
		{"2.0", true}, {"-0.0", true}, {"2e0", true}, {"20E-1", true},
		{"1.5e1", true}, {"1e+2", true}, {"1e2", true},
		{"100.000000000000000000000", true},
		{"0e-99999999999999999999", true},
		{"0.0e99999999999999999999", true},
		{"1e400", true},
		{"1e99999999999999999999", true},
		{"1e+99999999999999999999", true},
		{"2.5", false}, {"-2.5", false}, {"0.5", false},
		{"99.99999999999999999999", false},
		{"100.00000000000000001", false},
		{"1e-400", false}, {"-1e-400", false},
		{"0.00000000000000000001", false},
		{"0.99999999999999999999", false},
		{"1.00000000000000000001", false},
		{"15e-1", false},
		{"1.000000000000000000000000001e26", false},
		{"1.000000000000000000000000001e29", true},
		{"1.000000000000000000000000000001e29", false},
		{"1e-99999999999999999999", false},
		{"-1e-99999999999999999999", false},
		{"12345e-2", false},
		{"1200e-2", true},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, isIntegralDecimal(tc.input))
		})
	}
}

func TestIntegerArgumentNamesRecord(t *testing.T) {
	names := integerArgumentNames{}

	names.record("none", nil)
	names.record("empty", &jsonschema.Schema{})
	assert.Empty(t, names)

	names.record("mixed", &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{
		"zeta":     {Type: "integer"},
		"alpha":    {Types: []string{"integer", "null"}},
		"text":     {Type: "string"},
		"number":   {Type: "number"},
		"untyped":  {},
		"nullable": {Types: []string{"string", "null"}},
		"nilprop":  nil,
	}})
	assert.Equal(t, []string{"alpha", "zeta"}, names["mixed"])

	names.record("mixed", &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"only": {Type: "integer"}}})
	assert.Equal(t, []string{"only"}, names["mixed"], "a repeated call replaces the entry")

	names.record("mixed", &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"text": {Type: "string"}}})
	assert.NotContains(t, names, "mixed", "a repeated call without integers clears the entry")
}

func TestFractionalArgument(t *testing.T) {
	decode := func(raw string) any {
		value, ok := decodeArguments(json.RawMessage(raw))
		require.True(t, ok)
		return value
	}
	names := []string{"a", "b"}

	name, found := fractionalArgument(decode(`{"a":2,"b":2.5}`), names)
	assert.True(t, found)
	assert.Equal(t, "b", name)

	name, found = fractionalArgument(decode(`{"b":1e-400,"a":0.5}`), names)
	assert.True(t, found)
	assert.Equal(t, "a", name, "the first listed name is reported")

	for _, raw := range []string{
		`{"a":2.0,"b":1e400}`, `{"a":"2.5"}`, `{"a":null,"b":true}`, `{"a":{"x":2.5}}`,
		`{"a":[2.5]}`, `{"other":2.5}`, `{}`, `[2.5]`, `2.5`, `null`, `"2.5"`,
	} {
		_, found = fractionalArgument(decode(raw), names)
		assert.False(t, found, raw)
	}

	_, found = fractionalArgument(decode(`{"a":2.5}`), nil)
	assert.False(t, found, "an unlisted tool is never checked")
}

func TestFractionalArgumentMessage(t *testing.T) {
	assert.Equal(t,
		`validating "arguments": validating root: validating /properties/max_chunks: type: value has a fractional part, want "integer"`,
		fractionalArgumentMessage("max_chunks"))
	assert.Contains(t, fractionalArgumentMessage("a/b~c"), "/properties/a~1b~0c:")
}

// recordingHandler is a next handler that counts calls and keeps the request.
type recordingHandler struct {
	calls   int
	request mcp.Request
}

func (h *recordingHandler) handle(_ context.Context, _ string, req mcp.Request) (mcp.Result, error) {
	h.calls++
	h.request = req
	return &mcp.CallToolResult{}, nil
}

func callRequest(name, arguments string) *mcp.CallToolRequest {
	params := &mcp.CallToolParamsRaw{Name: name}
	if arguments != "" {
		params.Arguments = json.RawMessage(arguments)
	}
	return &mcp.CallToolRequest{Params: params}
}

func TestIntegerArgumentsMiddleware(t *testing.T) {
	integers := integerArgumentNames{
		"listed": {"count", "limit"},
	}
	cases := []struct {
		name      string
		tool      string
		arguments string
		rejected  string
		forwarded string
	}{
		{name: "unlisted tool passes through", tool: "other", arguments: `{"count":2.5}`, forwarded: `{"count":2.5}`},
		{name: "unknown tool passes through", tool: "", arguments: `{"count":2.5}`, forwarded: `{"count":2.5}`},
		{name: "integral forms are rewritten", tool: "listed", arguments: `{"count":2.0,"limit":1e1}`, forwarded: `{"count":2,"limit":10}`},
		{name: "first listed name is reported", tool: "listed", arguments: `{"limit":2.5,"count":1e-400}`, rejected: "count"},
		{name: "fraction in free-form value is kept", tool: "listed", arguments: `{"count":2,"meta":{"x":100.00000000000000001}}`, forwarded: `{"count":2,"meta":{"x":100.00000000000000001}}`},
		{name: "string value is left to the schema", tool: "listed", arguments: `{"count":"2.5"}`, forwarded: `{"count":"2.5"}`},
		{name: "malformed JSON is left to the SDK", tool: "listed", arguments: `{"count":2.5`, forwarded: `{"count":2.5`},
		{name: "trailing tokens are left to the SDK", tool: "listed", arguments: `{"count":2.5} {}`, forwarded: `{"count":2.5} {}`},
		{name: "null arguments", tool: "listed", arguments: `null`, forwarded: `null`},
		{name: "array arguments", tool: "listed", arguments: `[2.5]`, forwarded: `[2.5]`},
		{name: "no arguments", tool: "listed", arguments: ``, forwarded: ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := new(recordingHandler)
			handler := integerArguments(integers)(next.handle)
			req := callRequest(tc.tool, tc.arguments)
			result, err := handler(t.Context(), "tools/call", req)
			require.NoError(t, err)
			if tc.rejected != "" {
				assert.Zero(t, next.calls)
				call, ok := result.(*mcp.CallToolResult)
				require.True(t, ok)
				assert.True(t, call.IsError)
				assert.Equal(t, fractionalArgumentMessage(tc.rejected), toolResultText(call))
				return
			}
			assert.Equal(t, 1, next.calls)
			if tc.forwarded == "" {
				assert.Empty(t, req.Params.Arguments)
				return
			}
			if json.Valid([]byte(tc.forwarded)) {
				assert.JSONEq(t, tc.forwarded, string(req.Params.Arguments), "forwarded arguments")
			} else {
				assert.Equal(t, tc.forwarded, string(req.Params.Arguments), "malformed arguments are forwarded unchanged")
			}
		})
	}

	t.Run("other requests pass through", func(t *testing.T) {
		next := new(recordingHandler)
		handler := integerArguments(integers)(next.handle)
		_, err := handler(t.Context(), "tools/list", &mcp.ListToolsRequest{Params: &mcp.ListToolsParams{}})
		require.NoError(t, err)
		assert.Equal(t, 1, next.calls)
	})

	t.Run("nil params pass through", func(t *testing.T) {
		next := new(recordingHandler)
		handler := integerArguments(integers)(next.handle)
		_, err := handler(t.Context(), "tools/call", &mcp.CallToolRequest{})
		require.NoError(t, err)
		assert.Equal(t, 1, next.calls)
	})
}

func TestFractionalArgumentMessageIgnoresValueLength(t *testing.T) {
	long := "100." + strings.Repeat("0", 1<<16) + "1"
	value, ok := decodeArguments(json.RawMessage(`{"limit":` + long + `}`))
	require.True(t, ok)
	name, found := fractionalArgument(value, []string{"limit"})
	require.True(t, found)
	assert.Less(t, len(fractionalArgumentMessage(name)), 200)
}
