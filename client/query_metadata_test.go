package client_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordBody answers every request with response and keeps the last body.
func recordBody(t *testing.T, response string) (c *client.Client, last *string) {
	t.Helper()
	var body string
	c = newClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		body = string(sent)
		w.Header().Set("Content-Type", "application/json")
		_, err = io.WriteString(w, response)
		assert.NoError(t, err)
	})
	return c, &body
}

func TestQuerySendsEveryKindOfCondition(t *testing.T) {
	for name, tc := range map[string]struct {
		condition client.MetadataCondition
		want      string
	}{
		"equal text":      {client.MetadataCondition{Key: "department", Op: "eq", Value: "legal"}, `{"key":"department","op":"eq","value":"legal"}`},
		"equal number":    {client.MetadataCondition{Key: "year", Op: "eq", Value: 2024}, `{"key":"year","op":"eq","value":2024}`},
		"equal fraction":  {client.MetadataCondition{Key: "ratio", Op: "eq", Value: 0.5}, `{"key":"ratio","op":"eq","value":0.5}`},
		"equal flag":      {client.MetadataCondition{Key: "confidential", Op: "eq", Value: false}, `{"key":"confidential","op":"eq","value":false}`},
		"one of texts":    {client.MetadataCondition{Key: "tag", Op: "in", Value: []string{"a", "b"}}, `{"key":"tag","op":"in","value":["a","b"]}`},
		"one of mixed":    {client.MetadataCondition{Key: "tag", Op: "in", Value: []any{"a", 1, true}}, `{"key":"tag","op":"in","value":["a",1,true]}`},
		"at least number": {client.MetadataCondition{Key: "year", Op: "gte", Value: 2024}, `{"key":"year","op":"gte","value":2024}`},
		"at least date":   {client.MetadataCondition{Key: "signed", Op: "gte", Value: "2024-03-01"}, `{"key":"signed","op":"gte","value":"2024-03-01"}`},
		"at most number":  {client.MetadataCondition{Key: "year", Op: "lte", Value: 2030}, `{"key":"year","op":"lte","value":2030}`},
		"key with a dot":  {client.MetadataCondition{Key: "a.b", Op: "eq", Value: "x"}, `{"key":"a.b","op":"eq","value":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			c, body := recordBody(t, `{"answer":"ok"}`)
			_, err := c.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: []client.MetadataCondition{tc.condition}})
			require.NoError(t, err)
			require.JSONEq(t, `{"query":"q","filter_metadata":[`+tc.want+`]}`, *body)
		})
	}
}

func TestQuerySendsSeveralConditionsInOrder(t *testing.T) {
	c, body := recordBody(t, `{"answer":"ok"}`)
	_, err := c.Query(t.Context(), client.QueryRequest{
		Query: "Which notice periods apply?",
		FilterMetadata: []client.MetadataCondition{
			{Key: "department", Op: "eq", Value: "legal"},
			{Key: "year", Op: "gte", Value: 2024},
		},
		Collection: "contracts",
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"query":"Which notice periods apply?","collection":"contracts","filter_metadata":[`+
		`{"key":"department","op":"eq","value":"legal"},{"key":"year","op":"gte","value":2024}]}`, *body)
}

func TestQueryWithoutConditionsSendsTheBytesOfToday(t *testing.T) {
	c, body := recordBody(t, `{"answer":"ok"}`)
	req := client.QueryRequest{Query: "q", Mode: "local", MaxChunks: 4, Collection: "c"}
	_, err := c.Query(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, `{"query":"q","mode":"local","max_chunks":4,"collection":"c"}`, *body)

	_, err = c.Query(t.Context(), client.QueryRequest{Query: "q", AllowedDocumentIDs: []string{}})
	require.NoError(t, err)
	require.Equal(t, `{"query":"q","allowed_document_ids":[]}`, *body, "the allowlist keeps its own encoding")
}

func TestQueryKeepsAnEmptyListApartFromNil(t *testing.T) {
	c, body := recordBody(t, `{"answer":"ok"}`)
	_, err := c.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: nil})
	require.NoError(t, err)
	require.NotContains(t, *body, "filter_metadata")

	_, err = c.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: []client.MetadataCondition{}})
	require.NoError(t, err)
	require.JSONEq(t, `{"query":"q","filter_metadata":[]}`, *body, "the service refuses an empty list, so it must see it")
}

func TestQueryKeepsTheDigitsOfANumber(t *testing.T) {
	c, body := recordBody(t, `{"answer":"ok"}`)
	const large = "9007199254740993"
	for name, value := range map[string]any{"json.Number": json.Number(large), "int64": int64(9007199254740993)} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: []client.MetadataCondition{{Key: "id", Op: "eq", Value: value}}})
			require.NoError(t, err)
			require.Contains(t, *body, `"value":`+large+`}`)
		})
	}
	_, err := c.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: []client.MetadataCondition{{Key: "id", Op: "in", Value: []any{json.Number(large), json.Number("1.50")}}}})
	require.NoError(t, err)
	require.Contains(t, *body, `"value":[`+large+`,1.50]`)
}

func TestMetadataConditionDecodesNumbersExactly(t *testing.T) {
	var got client.MetadataCondition
	require.NoError(t, json.Unmarshal([]byte(`{"key":"id","op":"in","value":[9007199254740993,"a",true,1.50]}`), &got))
	require.Equal(t, client.MetadataCondition{Key: "id", Op: "in", Value: []any{json.Number("9007199254740993"), "a", true, json.Number("1.50")}}, got)

	var list []client.MetadataCondition
	require.NoError(t, json.Unmarshal([]byte(`[{"key":"a","op":"eq","value":12345678901234567890}]`), &list))
	require.Equal(t, json.Number("12345678901234567890"), list[0].Value)
	require.Error(t, json.Unmarshal([]byte(`{"key":1}`), &got))
}

func TestQueryReportsTheFilterRefusalsUnchanged(t *testing.T) {
	for name, tc := range map[string]struct {
		code    string
		message string
	}{
		"older server":   {"validation", `unknown field "filter_metadata"`},
		"grants mode":    {"validation", `filter_metadata is unavailable with AUTHZ_MODE=grants`},
		"empty list":     {"validation", `filter_metadata must have 1 to 8 conditions; leave it out for no filter`},
		"wrong operator": {"validation", `filter_metadata[0].op must be eq, in, gte or lte`},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(t, w, map[string]string{"error": tc.code, "message": tc.message})
			})
			_, err := c.Query(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: []client.MetadataCondition{{Key: "year", Op: "eq", Value: 1}}})
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Equal(t, tc.code, apiErr.Code)
			require.Equal(t, tc.message, apiErr.Message)
		})
	}
}

func TestQueryReportsWhetherTheFilterMatched(t *testing.T) {
	for name, tc := range map[string]struct {
		response string
		want     *bool
	}{
		"absent": {`{"answer":"ok"}`, nil},
		"true":   {`{"answer":"ok","filter_matched":true}`, new(true)},
		"false":  {`{"answer":"none","finish_reason":"no_evidence","filter_matched":false}`, new(false)},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := recordBody(t, tc.response)
			got, err := c.Query(t.Context(), client.QueryRequest{Query: "q"})
			require.NoError(t, err)
			require.Equal(t, tc.want, got.FilterMatched)
		})
	}
}

func TestQueryStreamSendsConditionsAndReadsTheMatch(t *testing.T) {
	for name, tc := range map[string]struct {
		context string
		want    *bool
	}{
		"absent": {`{"mode":"LOCAL"}`, nil},
		"true":   {`{"mode":"LOCAL","filter_matched":true}`, new(true)},
		"false":  {`{"mode":"LOCAL","filter_matched":false}`, new(false)},
	} {
		t.Run(name, func(t *testing.T) {
			var body string
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				sent, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				body = string(sent)
				w.Header().Set("Content-Type", "text/event-stream")
				_, err = io.WriteString(w, "event: context\ndata: "+tc.context+"\n\nevent: done\ndata: {}\n\n")
				assert.NoError(t, err)
			})
			var streamed client.QueryStreamContext
			require.NoError(t, c.QueryStream(t.Context(), client.QueryRequest{Query: "q", FilterMetadata: []client.MetadataCondition{{Key: "year", Op: "gte", Value: 2024}}}, func(event client.Event) error {
				if event.Type == "context" {
					return json.Unmarshal(event.Data, &streamed)
				}
				return nil
			}))
			require.JSONEq(t, `{"query":"q","filter_metadata":[{"key":"year","op":"gte","value":2024}]}`, body)
			require.Equal(t, tc.want, streamed.FilterMatched)
		})
	}
}
