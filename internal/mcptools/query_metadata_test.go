package mcptools

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filterServer answers every query with the current response and records what it received.
type filterServer struct {
	session  *mcp.ClientSession
	url      string
	recorder *httpRequestRecorder
	respond  func(http.ResponseWriter)
}

func newFilterServer(t *testing.T) *filterServer {
	t.Helper()
	f := &filterServer{recorder: new(httpRequestRecorder)}
	f.respond = func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"answer":"ok","finish_reason":"stop","mode":"LOCAL","chunks_used":1,"scored_chunks":[{"doc_id":"a","doc_type":"guide","text":"one"}]}`)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		f.recorder.record(recordedHTTPRequest{method: r.Method, path: r.URL.Path, body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		f.respond(w)
	}))
	t.Cleanup(s.Close)
	f.url = s.URL
	f.session = connectServer(t, config{baseURL: s.URL, token: "synthetic-token", timeout: 30 * time.Second})
	return f
}

func (f *filterServer) call(t *testing.T, arguments string) *mcp.CallToolResult {
	t.Helper()
	result, err := f.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_query", Arguments: json.RawMessage(arguments)})
	require.NoError(t, err)
	return result
}

func TestQueryToolFilterSchema(t *testing.T) {
	f := newFilterServer(t)
	listed, err := f.session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var input, output jsonschema.Schema
	for _, tool := range listed.Tools {
		if tool.Name != "quarry_query" {
			continue
		}
		for schema, raw := range map[*jsonschema.Schema]any{&input: tool.InputSchema, &output: tool.OutputSchema} {
			encoded, marshalErr := json.Marshal(raw)
			require.NoError(t, marshalErr)
			require.NoError(t, json.Unmarshal(encoded, schema))
		}
	}

	filter := input.Properties["filter_metadata"]
	require.NotNil(t, filter)
	require.Equal(t, "array", filter.Type, "null is refused, because it would search without the filter")
	require.NotContains(t, input.Required, "filter_metadata")
	require.Equal(t, 1, *filter.MinItems)
	require.Equal(t, 8, *filter.MaxItems)
	for _, phrase := range []string{"{key, op, value}", "upper and lower case", "matches nothing", "quarry_get_document", "include_metadata", "not an access restriction"} {
		require.Contains(t, filter.Description, phrase)
	}

	condition := filter.Items
	require.ElementsMatch(t, []string{"key", "op", "value"}, condition.Required)
	require.NotNil(t, condition.AdditionalProperties)
	require.Equal(t, []any{"eq", "in", "gte", "lte"}, condition.Properties["op"].Enum)
	require.Equal(t, 1, *condition.Properties["key"].MinLength)
	value := condition.Properties["value"]
	require.ElementsMatch(t, []string{"string", "number", "boolean", "array"}, value.Types)
	require.ElementsMatch(t, []string{"string", "number", "boolean"}, value.Items.Types)
	require.Equal(t, 1, *value.MinItems)
	require.Equal(t, 20, *value.MaxItems)

	matched := output.Properties["filter_matched"]
	require.NotNil(t, matched)
	require.NotContains(t, output.Required, "filter_matched", "a query without conditions has no such field")
}

func TestQueryToolSendsMetadataConditions(t *testing.T) {
	f := newFilterServer(t)
	for name, tc := range map[string]struct {
		condition string
		sent      string
	}{
		"equal text":     {`{"key":"department","op":"eq","value":"legal"}`, `{"key":"department","op":"eq","value":"legal"}`},
		"equal number":   {`{"key":"year","op":"eq","value":2024}`, `{"key":"year","op":"eq","value":2024}`},
		"equal flag":     {`{"key":"confidential","op":"eq","value":false}`, `{"key":"confidential","op":"eq","value":false}`},
		"one of":         {`{"key":"tag","op":"in","value":["a",2,true]}`, `{"key":"tag","op":"in","value":["a",2,true]}`},
		"at least":       {`{"key":"signed","op":"gte","value":"2024-03-01"}`, `{"key":"signed","op":"gte","value":"2024-03-01"}`},
		"at most":        {`{"key":"year","op":"lte","value":2030}`, `{"key":"year","op":"lte","value":2030}`},
		"whole decimal":  {`{"key":"year","op":"eq","value":2024.0}`, `{"key":"year","op":"eq","value":2024}`},
		"large integer":  {`{"key":"id","op":"eq","value":9007199254740993}`, `{"key":"id","op":"eq","value":9007199254740993}`},
		"long fraction":  {`{"key":"ratio","op":"gte","value":0.12345678901234567891}`, `{"key":"ratio","op":"gte","value":0.12345678901234567891}`},
		"trailing zero":  {`{"key":"price","op":"eq","value":10.50}`, `{"key":"price","op":"eq","value":10.50}`},
		"large in-list":  {`{"key":"id","op":"in","value":[9007199254740993,1234567890123456789]}`, `{"key":"id","op":"in","value":[9007199254740993,1234567890123456789]}`},
		"key with a dot": {`{"key":"a.b","op":"eq","value":"x"}`, `{"key":"a.b","op":"eq","value":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			f.recorder.drain()
			result := f.call(t, `{"query":"q","filter_metadata":[`+tc.condition+`]}`)
			require.False(t, result.IsError, "%v", result.Content)
			requests := f.recorder.drain()
			require.Len(t, requests, 1)
			require.Equal(t, `{"query":"q","filter_metadata":[`+tc.sent+`]}`, requests[0].body)
		})
	}
}

func TestQueryToolSendsTheBytesOfTheClient(t *testing.T) {
	f := newFilterServer(t)
	f.recorder.drain()
	require.False(t, f.call(t, `{"query":"Which notice periods apply?","filter_metadata":[{"key":"department","op":"eq","value":"legal"},{"key":"year","op":"gte","value":2024}],"collection":"contracts"}`).IsError)
	toolBody := f.recorder.drain()[0].body

	want, err := json.Marshal(client.QueryRequest{
		Query:      "Which notice periods apply?",
		Collection: "contracts",
		FilterMetadata: []client.MetadataCondition{
			{Key: "department", Op: "eq", Value: "legal"},
			{Key: "year", Op: "gte", Value: 2024},
		},
	})
	require.NoError(t, err)
	require.Equal(t, string(want), toolBody, "the tool and the Go client send the same request")

	require.False(t, f.call(t, `{"query":"q","collection":"contracts"}`).IsError)
	require.Equal(t, `{"query":"q","collection":"contracts"}`, f.recorder.drain()[0].body, "no filter, the request of today")
}

func TestQueryToolRefusesWrongConditionsWithoutARequest(t *testing.T) {
	f := newFilterServer(t)
	many := strings.Repeat(`{"key":"k","op":"eq","value":1},`, 8) + `{"key":"k","op":"eq","value":1}`
	values := "1" + strings.Repeat(",1", 20)
	for name, arguments := range map[string]string{
		"null list":           `{"query":"q","filter_metadata":null}`,
		"empty list":          `{"query":"q","filter_metadata":[]}`,
		"not a list":          `{"query":"q","filter_metadata":{"key":"k","op":"eq","value":1}}`,
		"nine conditions":     `{"query":"q","filter_metadata":[` + many + `]}`,
		"unknown operator":    `{"query":"q","filter_metadata":[{"key":"k","op":"like","value":"a"}]}`,
		"missing operator":    `{"query":"q","filter_metadata":[{"key":"k","value":"a"}]}`,
		"missing value":       `{"query":"q","filter_metadata":[{"key":"k","op":"eq"}]}`,
		"null value":          `{"query":"q","filter_metadata":[{"key":"k","op":"eq","value":null}]}`,
		"object value":        `{"query":"q","filter_metadata":[{"key":"k","op":"eq","value":{"a":1}}]}`,
		"empty list value":    `{"query":"q","filter_metadata":[{"key":"k","op":"in","value":[]}]}`,
		"twenty one values":   `{"query":"q","filter_metadata":[{"key":"k","op":"in","value":[` + values + `]}]}`,
		"nested list value":   `{"query":"q","filter_metadata":[{"key":"k","op":"in","value":[[1]]}]}`,
		"empty key":           `{"query":"q","filter_metadata":[{"key":"","op":"eq","value":1}]}`,
		"extra property":      `{"query":"q","filter_metadata":[{"key":"k","op":"eq","value":1,"path":"a.b"}]}`,
		"misspelled argument": `{"query":"q","filter_metadata_":[{"key":"k","op":"eq","value":1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f.recorder.drain()
			result := f.call(t, arguments)
			require.True(t, result.IsError)
			require.Contains(t, toolResultText(result), `validating "arguments"`)
			require.Empty(t, f.recorder.drain(), "a refused call must not reach the service")
		})
	}
}

func TestQueryToolReturnsWhetherTheFilterMatched(t *testing.T) {
	f := newFilterServer(t)
	const request = `{"query":"q","filter_metadata":[{"key":"year","op":"eq","value":2024}]}`
	for name, tc := range map[string]struct {
		response string
		want     any
	}{
		"absent": {`{"answer":"ok","scored_chunks":[]}`, nil},
		"true":   {`{"answer":"ok","filter_matched":true,"scored_chunks":[]}`, true},
		"false":  {`{"answer":"none","finish_reason":"no_evidence","filter_matched":false,"scored_chunks":[]}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			f.respond = func(w http.ResponseWriter) { _, _ = io.WriteString(w, tc.response) }
			result := f.call(t, request)
			require.False(t, result.IsError, "%v", result.Content)
			got, present := jsonObject(t, result.StructuredContent)["filter_matched"]
			require.Equal(t, tc.want != nil, present)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestQueryToolReturnsTheDocumentsOfTheHTTPRequest(t *testing.T) {
	f := newFilterServer(t)
	f.respond = func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"answer":"ok","finish_reason":"stop","mode":"LOCAL","chunks_used":2,"filter_matched":true,"scored_chunks":[`+
			`{"doc_id":"a","doc_type":"guide","chunk_index":3,"score":0.9,"matched_by":["vector","words"],"table_rows":{"first":41,"last":80,"total":300},"table_heading":"2023: Shops","text":"one"},{"doc_id":"b","doc_type":"guide","text":"two"}]}`)
	}
	conditions := []client.MetadataCondition{{Key: "year", Op: "gte", Value: 2024}}
	api, err := client.New(f.url, client.WithServiceToken("synthetic-token"))
	require.NoError(t, err)
	direct, err := api.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: conditions})
	require.NoError(t, err)

	result := f.call(t, `{"query":"q","filter_metadata":[{"key":"year","op":"gte","value":2024}]}`)
	require.False(t, result.IsError, "%v", result.Content)
	chunks := jsonObject(t, result.StructuredContent)["chunks"].([]any)
	require.Len(t, chunks, len(direct.ScoredChunks))
	for i, chunk := range direct.ScoredChunks {
		require.Equal(t, chunk.DocID, chunks[i].(map[string]any)["doc_id"])
		if chunk.MatchedBy == nil {
			require.NotContains(t, chunks[i], "matched_by")
			require.NotContains(t, chunks[i], "table_rows")
			require.NotContains(t, chunks[i], "table_heading")
		} else {
			require.Equal(t, []any{"vector", "words"}, chunks[i].(map[string]any)["matched_by"])
			require.Equal(t, map[string]any{"first": 41.0, "last": 80.0, "total": 300.0}, chunks[i].(map[string]any)["table_rows"])
			require.Equal(t, &client.TableRows{First: 41, Last: 80, Total: 300}, chunk.TableRows)
			require.Equal(t, "2023: Shops", chunks[i].(map[string]any)["table_heading"])
			require.Equal(t, "2023: Shops", chunk.TableHeading)
		}
	}
	requests := f.recorder.drain()
	require.Len(t, requests, 2)
	require.Equal(t, requests[0].body, requests[1].body, "the HTTP request and the tool call send the same body")
}

func TestQueryToolShowsTheRefusalOfTheService(t *testing.T) {
	f := newFilterServer(t)
	for name, message := range map[string]string{
		"older server": `unknown field \"filter_metadata\"`,
		"grants mode":  `filter_metadata is unavailable with AUTHZ_MODE=grants`,
	} {
		t.Run(name, func(t *testing.T) {
			f.respond = func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"validation","message":"`+message+`"}`)
			}
			result := f.call(t, `{"query":"q","filter_metadata":[{"key":"year","op":"eq","value":2024}]}`)
			require.True(t, result.IsError)
			require.Contains(t, toolResultText(result), strings.ReplaceAll(message, `\"`, `"`))
			require.Contains(t, toolResultText(result), "400")
		})
	}
}
