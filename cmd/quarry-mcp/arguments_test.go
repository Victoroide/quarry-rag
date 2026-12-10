package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

// toolResultText returns the text of the first content item of a tool result.
func toolResultText(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return ""
	}
	return text.Text
}

type recordedHTTPRequest struct {
	method   string
	path     string
	rawQuery string
	body     string
}

type httpRequestRecorder struct {
	mu       sync.Mutex
	requests []recordedHTTPRequest
}

func (r *httpRequestRecorder) record(req recordedHTTPRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req)
}

func (r *httpRequestRecorder) drain() []recordedHTTPRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]recordedHTTPRequest(nil), r.requests...)
	r.requests = nil
	return out
}

type integerProperty struct {
	path    []string
	minimum float64
	hasMin  bool
}

func schemaHasIntegerType(node map[string]any) bool {
	if typ, ok := node["type"].(string); ok && typ == "integer" {
		return true
	}
	if types, ok := node["type"].([]any); ok {
		for _, item := range types {
			if s, ok := item.(string); ok && s == "integer" {
				return true
			}
		}
	}
	return false
}

// integerPathArray marks a schema array level in an integerProperty path.
const integerPathArray = "[]"

// findIntegerProperties returns every integer-typed value position reachable
// from a tool input schema. It follows properties, items, anyOf, oneOf, allOf
// and local $ref pointers into $defs, so integer fields added later are
// covered without touching the test.
func findIntegerProperties(root map[string]any) []integerProperty {
	found := make(map[string]integerProperty)
	var walk func(node map[string]any, path []string, refs map[string]bool)
	walk = func(node map[string]any, path []string, refs map[string]bool) {
		if ref, ok := node["$ref"].(string); ok {
			target := resolveLocalRef(root, ref)
			if target == nil || refs[ref] {
				return
			}
			next := make(map[string]bool, len(refs)+1)
			for k := range refs {
				next[k] = true
			}
			next[ref] = true
			walk(target, path, next)
		}
		if len(path) > 0 && schemaHasIntegerType(node) {
			key := strings.Join(path, "/")
			prop := found[key]
			prop.path = path
			if minVal, ok := node["minimum"].(float64); ok {
				prop.minimum = minVal
				prop.hasMin = true
			}
			found[key] = prop
		}
		if props, ok := node["properties"].(map[string]any); ok {
			for key, raw := range props {
				if child, ok := raw.(map[string]any); ok {
					walk(child, append(slices.Clone(path), key), refs)
				}
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			walk(items, append(slices.Clone(path), integerPathArray), refs)
		}
		for _, keyword := range []string{"anyOf", "oneOf", "allOf"} {
			branches, _ := node[keyword].([]any)
			for _, raw := range branches {
				if branch, ok := raw.(map[string]any); ok {
					walk(branch, path, refs)
				}
			}
		}
	}
	walk(root, nil, nil)

	out := make([]integerProperty, 0, len(found))
	for _, prop := range found {
		out = append(out, prop)
	}
	slices.SortFunc(out, func(a, b integerProperty) int {
		return strings.Compare(strings.Join(a.path, "/"), strings.Join(b.path, "/"))
	})
	return out
}

// resolveLocalRef resolves a same-document pointer such as "#/$defs/name".
func resolveLocalRef(root map[string]any, ref string) map[string]any {
	pointer, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil
	}
	cur := root
	for _, segment := range strings.Split(pointer, "/") {
		next, ok := cur[segment].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}

// buildArgumentsJSON places rawValue at path inside base, creating one object
// per named segment and a single-element array per integerPathArray segment.
func buildArgumentsJSON(t *testing.T, base map[string]any, path []string, rawValue json.RawMessage) json.RawMessage {
	t.Helper()
	var nest func(path []string) any
	nest = func(path []string) any {
		switch {
		case len(path) == 0:
			return rawValue
		case path[0] == integerPathArray:
			return []any{nest(path[1:])}
		default:
			return map[string]any{path[0]: nest(path[1:])}
		}
	}
	root := make(map[string]any, len(base)+1)
	for k, v := range base {
		root[k] = v
	}
	require.NotEqual(t, integerPathArray, path[0], "tool arguments are always an object")
	root[path[0]] = nest(path[1:])
	encoded, err := json.Marshal(root)
	require.NoError(t, err)
	return encoded
}

func TestFindIntegerPropertiesWalksSchemaKeywords(t *testing.T) {
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{
		"type": "object",
		"properties": {
			"plain": {"type": "integer", "minimum": 3},
			"text": {"type": "string"},
			"nullable": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
			"either": {"oneOf": [{"type": "integer"}, {"type": "string"}]},
			"both": {"allOf": [{"type": "integer", "minimum": 1}, {"minimum": 0}]},
			"list": {"type": "array", "items": {"type": "integer"}},
			"nested": {"type": "object", "properties": {"deep": {"type": ["integer", "null"]}}},
			"ref": {"$ref": "#/$defs/count"},
			"refs": {"type": "array", "items": {"$ref": "#/$defs/holder"}}
		},
		"$defs": {
			"count": {"type": "integer"},
			"holder": {"type": "object", "properties": {"self": {"$ref": "#/$defs/holder"}, "n": {"type": "integer"}}}
		}
	}`), &schema))

	var got []string
	for _, prop := range findIntegerProperties(schema) {
		got = append(got, strings.Join(prop.path, "."))
	}
	assert.Equal(t, []string{
		"both", "either", "list.[]", "nested.deep", "nullable", "plain",
		"ref", "refs.[].n",
	}, got)

	built := buildArgumentsJSON(t, map[string]any{"query": "q"}, []string{"refs", integerPathArray, "n"}, json.RawMessage("2.0"))
	assert.JSONEq(t, `{"query":"q","refs":[{"n":2.0}]}`, string(built))
}

func newArgumentTestServer(t *testing.T) (*mcp.ClientSession, *httpRequestRecorder, string) {
	t.Helper()
	recorder := new(httpRequestRecorder)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "sample.txt"), []byte("hello"), 0o600))

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		recorder.record(recordedHTTPRequest{
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			body:     string(body),
		})
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /documents":
			_, _ = io.WriteString(w, `{"documents":[],"count":0,"next_after":null}`)
		case "POST /query":
			_, _ = io.WriteString(w, `{"answer":"ok","finish_reason":"stop","mode":"auto","chunks_used":0,"context_chunks":0,"scored_chunks":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not_found","message":"unexpected route"}`)
		}
	}))
	t.Cleanup(s.Close)

	cs := connectServer(t, config{
		baseURL:   s.URL,
		token:     "synthetic-token",
		timeout:   time.Second,
		fileRoots: []string{root},
	})
	return cs, recorder, root
}

func TestToolIntegerArgumentsAcceptIntegralForms(t *testing.T) {
	cs, recorder, root := newArgumentTestServer(t)

	listed, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)

	minimalArgs := map[string]map[string]any{
		"quarry_list_documents":  {},
		"quarry_query":           {"query": "q"},
		"quarry_get_document":    {"document_id": mcpDeleteID},
		"quarry_delete_document": {"document_id": mcpDeleteID},
		"quarry_ingest_text":     {"content": "hello"},
		"quarry_ingest_file":     {"path": filepath.Join(root, "sample.txt")},
	}

	discovered := make(map[string]recordedHTTPRequest)
	for _, tool := range listed.Tools {
		encoded, marshalErr := json.Marshal(tool.InputSchema)
		require.NoError(t, marshalErr)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(encoded, &schema))

		props := findIntegerProperties(schema)
		for _, prop := range props {
			propKey := tool.Name + "." + strings.Join(prop.path, ".")
			base, ok := minimalArgs[tool.Name]
			require.True(t, ok, "add minimal required arguments for %s to cover integer property %s", tool.Name, propKey)

			n := 2
			if prop.hasMin && int(math.Ceil(prop.minimum)) > n {
				n = int(math.Ceil(prop.minimum))
			}

			forms := []string{
				fmt.Sprintf("%d", n),
				fmt.Sprintf("%d.0", n),
				fmt.Sprintf("%de0", n),
				fmt.Sprintf("%d0E-1", n),
			}

			var baselineReq recordedHTTPRequest
			var baselineIsError bool
			for i, form := range forms {
				t.Run(propKey+"/"+form, func(t *testing.T) {
					recorder.drain()
					raw := buildArgumentsJSON(t, base, prop.path, json.RawMessage(form))
					result, callErr := cs.CallTool(t.Context(), &mcp.CallToolParams{
						Name:      tool.Name,
						Arguments: raw,
					})
					require.NoError(t, callErr)
					require.False(t, result.IsError, "call %s with %s failed: %v", tool.Name, string(raw), result.Content)
					reqs := recorder.drain()
					require.Len(t, reqs, 1, "expected one upstream HTTP request for %s=%s", propKey, form)
					if i == 0 {
						baselineReq = reqs[0]
						baselineIsError = result.IsError
					} else {
						assert.Equal(t, baselineIsError, result.IsError)
						assert.Equal(t, baselineReq, reqs[0])
					}
				})
			}
			discovered[propKey] = baselineReq

			for _, invalid := range []string{fmt.Sprintf("%d.5", n), "null", "1e400"} {
				t.Run(propKey+"/reject/"+invalid, func(t *testing.T) {
					recorder.drain()
					raw := buildArgumentsJSON(t, base, prop.path, json.RawMessage(invalid))
					result, callErr := cs.CallTool(t.Context(), &mcp.CallToolParams{
						Name:      tool.Name,
						Arguments: raw,
					})
					if callErr == nil {
						require.True(t, result.IsError, "expected %s=%s to be rejected", propKey, invalid)
					}
					assert.Empty(t, recorder.drain(), "rejected %s=%s must not reach upstream", propKey, invalid)
				})
			}
		}
	}

	require.Contains(t, discovered, "quarry_list_documents.limit")
	assert.Equal(t, "GET", discovered["quarry_list_documents.limit"].method)
	assert.Equal(t, "/documents", discovered["quarry_list_documents.limit"].path)
	assert.Equal(t, "limit=2", discovered["quarry_list_documents.limit"].rawQuery)

	require.Contains(t, discovered, "quarry_query.max_chunks")
	assert.Equal(t, "POST", discovered["quarry_query.max_chunks"].method)
	assert.Equal(t, "/query", discovered["quarry_query.max_chunks"].path)
	var queryBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(discovered["quarry_query.max_chunks"].body), &queryBody))
	assert.EqualValues(t, 2, queryBody["max_chunks"])
}

func TestToolCallNullArguments(t *testing.T) {
	cs, recorder, _ := newArgumentTestServer(t)

	listResult, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "quarry_list_documents",
		Arguments: json.RawMessage("null"),
	})
	require.NoError(t, err)
	require.False(t, listResult.IsError, "%v", listResult.Content)
	reqs := recorder.drain()
	require.Len(t, reqs, 1)
	assert.Equal(t, "GET", reqs[0].method)
	assert.Equal(t, "/documents", reqs[0].path)
	assert.Equal(t, "limit=100", reqs[0].rawQuery)

	getResult, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "quarry_get_document",
		Arguments: json.RawMessage("null"),
	})
	require.NoError(t, err)
	require.True(t, getResult.IsError, "null arguments on a tool with required arguments must return IsError")
	assert.Empty(t, recorder.drain(), "rejected null arguments must not reach upstream")

	followUp, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "quarry_list_documents",
		Arguments: json.RawMessage("{}"),
	})
	require.NoError(t, err)
	require.False(t, followUp.IsError, "session must remain usable after null-argument validation error: %v", followUp.Content)
	reqs = recorder.drain()
	require.Len(t, reqs, 1)
	assert.Equal(t, "GET", reqs[0].method)
	assert.Equal(t, "/documents", reqs[0].path)
	assert.Equal(t, "limit=100", reqs[0].rawQuery)
}

func TestToolIntegerArgumentsConcurrentCalls(t *testing.T) {
	cs, recorder, _ := newArgumentTestServer(t)

	var wg sync.WaitGroup
	forms := []string{`{"limit":2.0}`, `{"limit":2e0}`, `{"limit":20E-1}`, `{"limit":2}`}
	for i := range 16 {
		form := forms[i%len(forms)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "quarry_list_documents",
				Arguments: json.RawMessage(form),
			})
			assert.NoError(t, err)
			if result != nil {
				assert.False(t, result.IsError, "call with %s failed: %v", form, result.Content)
			}
		}()
	}
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "quarry_list_documents",
				Arguments: json.RawMessage(`{"limit":100.00000000000000001}`),
			})
			assert.NoError(t, err)
			if result != nil {
				assert.True(t, result.IsError)
				assert.Equal(t, fractionalArgumentMessage("limit"), toolResultText(result))
			}
		}()
	}
	wg.Wait()

	reqs := recorder.drain()
	require.Len(t, reqs, 16)
	for _, req := range reqs {
		assert.Equal(t, "GET", req.method)
		assert.Equal(t, "/documents", req.path)
		assert.Equal(t, "limit=2", req.rawQuery)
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
