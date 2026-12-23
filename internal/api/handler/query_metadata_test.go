package handler

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	conditionsRefusal = "filter_metadata must have 1 to 8 conditions; leave it out for no filter"
	shapeRefusal      = "filter_metadata[0] must have exactly key, op and value"
	keyRefusal        = "filter_metadata[0].key must be a string of 1 to 256 bytes without NUL characters"
	opRefusal         = "filter_metadata[0].op must be eq, in, gte or lte"
	equalRefusal      = "filter_metadata[0].value must be a string of at most 1024 bytes, a number or a boolean"
	listRefusal       = "filter_metadata[0].value must be a list of 1 to 20 strings of at most 1024 bytes, numbers or booleans"
	orderRefusal      = "filter_metadata[0].value must be a string of at most 1024 bytes or a number"
	nulRefusal        = "filter_metadata[0].value must be without NUL characters"
	numberRefusal     = "filter_metadata[0].value must be a number with an exponent from -1000000 to 1000000 and at most 16383 digits after the decimal point"
)

func decodeFilter(raw string) (metadataFilter, error) {
	var filter metadataFilter
	err := json.Unmarshal([]byte(raw), &filter)
	return filter, err
}

func repeated(item string, n int) string {
	return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
}

func TestMetadataFilterTypesOfEveryOperator(t *testing.T) {
	values := []struct {
		json string
		want any
	}{
		{`"legal"`, "legal"},
		{`""`, ""},
		{`2024`, json.Number("2024")},
		{`-1.50e3`, json.Number("-1.50e3")},
		{`true`, true},
		{`false`, false},
		{`null`, nil},
		{`{"a":1}`, nil},
		{`[]`, nil},
		{`["legal",7,true]`, []any{"legal", json.Number("7"), true}},
		{`["legal",null]`, nil},
		{`[["legal"]]`, nil},
		{`[{"a":1}]`, nil},
	}
	for op, refusal := range map[domain.MetadataOperator]string{
		domain.MetadataEqual: equalRefusal, domain.MetadataIn: listRefusal, domain.MetadataAtLeast: orderRefusal, domain.MetadataAtMost: orderRefusal,
	} {
		for _, value := range values {
			t.Run(string(op)+" "+value.json, func(t *testing.T) {
				_, isBool := value.want.(bool)
				_, isList := value.want.([]any)
				accepted := value.want != nil && isList == (op == domain.MetadataIn) && (!isBool || op == domain.MetadataEqual)
				filter, err := decodeFilter(fmt.Sprintf(`[{"key":"field","op":%q,"value":%s}]`, op, value.json))
				if !accepted {
					require.EqualError(t, err, refusal)
					require.Nil(t, filter)
					return
				}
				require.NoError(t, err)
				require.Equal(t, metadataFilter{{Key: "field", Op: op, Value: value.want}}, filter)
			})
		}
	}
}

func TestMetadataFilterLimits(t *testing.T) {
	condition := func(key, op, value string) string {
		return `[{"key":` + key + `,"op":` + op + `,"value":` + value + `}]`
	}
	text := func(n int) string { return `"` + strings.Repeat("k", n) + `"` }
	one := strings.Trim(condition(`"a"`, `"eq"`, `1`), "[]")
	for _, tc := range []struct{ name, raw, refusal string }{
		{"null", `null`, conditionsRefusal},
		{"no condition", `[]`, conditionsRefusal},
		{"one condition", repeated(one, 1), ""},
		{"eight conditions", repeated(one, 8), ""},
		{"nine conditions", repeated(one, 9), conditionsRefusal},
		{"object", `{}`, "filter_metadata must be an array"},
		{"text", `"eq"`, "filter_metadata must be an array"},
		{"condition is text", `["a"]`, shapeRefusal},
		{"condition is null", `[null]`, shapeRefusal},
		{"condition is a list", `[[]]`, shapeRefusal},
		{"empty condition", `[{}]`, shapeRefusal},
		{"unknown field", `[{"key":"a","op":"eq","value":1,"or":[]}]`, shapeRefusal},
		{"unknown field instead of value", `[{"key":"a","op":"eq","values":1}]`, shapeRefusal},
		{"missing key", `[{"op":"eq","value":1}]`, shapeRefusal},
		{"missing op", `[{"key":"a","value":1}]`, shapeRefusal},
		{"missing value", `[{"key":"a","op":"eq"}]`, shapeRefusal},
		{"repeated field", `[{"key":"a","op":"eq","value":1,"value":2}]`, shapeRefusal},
		{"repeated escaped field", `[{"key":"a","op":"eq","value":1,"valu\u0065":2}]`, shapeRefusal},
		{"field in another case", `[{"Key":"a","op":"eq","value":1}]`, shapeRefusal},
		{"refusal names the second condition", `[` + one + `,{}]`, strings.Replace(shapeRefusal, "[0]", "[1]", 1)},
		{"empty key", condition(`""`, `"eq"`, `1`), keyRefusal},
		{"longest key", condition(text(256), `"eq"`, `1`), ""},
		{"long key", condition(text(257), `"eq"`, `1`), keyRefusal},
		{"long key in bytes", condition(`"`+strings.Repeat("é", 129)+`"`, `"eq"`, `1`), keyRefusal},
		{"numeric key", condition(`1`, `"eq"`, `1`), keyRefusal},
		{"null key", condition(`null`, `"eq"`, `1`), keyRefusal},
		{"NUL in key", condition(`"a\u0000"`, `"eq"`, `1`), keyRefusal},
		{"unknown operator", condition(`"a"`, `"ne"`, `1`), opRefusal},
		{"operator in another case", condition(`"a"`, `"EQ"`, `1`), opRefusal},
		{"empty operator", condition(`"a"`, `""`, `1`), opRefusal},
		{"null operator", condition(`"a"`, `null`, `1`), opRefusal},
		{"numeric operator", condition(`"a"`, `1`, `1`), opRefusal},
		{"longest text", condition(`"a"`, `"eq"`, text(1024)), ""},
		{"long text", condition(`"a"`, `"eq"`, text(1025)), equalRefusal},
		{"long text to compare", condition(`"a"`, `"gte"`, text(1025)), orderRefusal},
		{"NUL in text", condition(`"a"`, `"eq"`, `"b\u0000"`), nulRefusal},
		{"no value in the list", condition(`"a"`, `"in"`, `[]`), listRefusal},
		{"one value in the list", condition(`"a"`, `"in"`, repeated("1", 1)), ""},
		{"longest list", condition(`"a"`, `"in"`, repeated("1", 20)), ""},
		{"long list", condition(`"a"`, `"in"`, repeated("1", 21)), listRefusal},
		{"long text in the list", condition(`"a"`, `"in"`, `[1,`+text(1025)+`]`), listRefusal},
		{"NUL in the list", condition(`"a"`, `"in"`, `[1,"\u0000"]`), nulRefusal},
		{"most digits after the point", condition(`"a"`, `"eq"`, "0."+strings.Repeat("1", 16383)), ""},
		{"too many digits after the point", condition(`"a"`, `"eq"`, "0."+strings.Repeat("1", 16384)), numberRefusal},
		{"largest exponent of zero", condition(`"a"`, `"lte"`, "0e1000000"), ""},
		{"exponent of zero out of range", condition(`"a"`, `"lte"`, "0e1000001"), numberRefusal},
		{"number longer than all metadata", condition(`"a"`, `"in"`, "[1e65536]"), numberRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter, err := decodeFilter(tc.raw)
			if tc.refusal != "" {
				require.EqualError(t, err, tc.refusal)
				require.Nil(t, filter)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, filter)
		})
	}
}

// The values of a list are decoded one by one, never into the text they come from.
func TestMetadataFilterKeepsEveryValue(t *testing.T) {
	raw := `[{"key":"a.b","op":"in","value":["first","second",9007199254740993,1.10,false,"\ud83d"]},{"value":"2024-03-01","op":"gte","key":"$ \"@\" \\"}]`
	filter, err := decodeFilter(raw)
	require.NoError(t, err)
	require.Equal(t, metadataFilter{
		{Key: "a.b", Op: domain.MetadataIn, Value: []any{"first", "second", json.Number("9007199254740993"), json.Number("1.10"), false, "\ufffd"}},
		{Key: `$ "@" \`, Op: domain.MetadataAtLeast, Value: "2024-03-01"},
	}, filter)
}

// The first unknown field refuses a condition, however many follow.
func TestMetadataFilterStopsAtAnUnknownField(t *testing.T) {
	names := make([]string, 60_000)
	for i := range names {
		names[i] = fmt.Sprintf(`"field %d":1`, i)
	}
	body := []byte(`{"filter_metadata":[{` + strings.Join(names, ",") + `}]}`)
	var err error
	allocated := allocatedBytes(func() { err = decodeJSONObject(body, &QueryRequest{}) })
	require.EqualError(t, err, shapeRefusal)
	require.Less(t, float64(allocated), float64(12*len(body)))
}

// The reader of a body replaces long texts and shortens long numbers of other
// fields. A condition with a changed value would match other documents.
func TestMetadataFilterValuesArriveWhole(t *testing.T) {
	text := strings.Repeat("a", 1023) + "b"
	escaped := strings.Repeat(`\u0061`, 1023) + "b"
	number := "0." + strings.Repeat("1", 5000) + "2"
	for name, tc := range map[string]struct {
		value, refusal string
		want           any
	}{
		"longest text":               {value: `"` + text + `"`, want: text},
		"longest text, escaped":      {value: `"` + escaped + `"`, want: text},
		"text over the limit":        {value: `"` + text + `b"`, refusal: equalRefusal},
		"text far over the limit":    {value: `"` + strings.Repeat("a", 600_000) + `"`, refusal: equalRefusal},
		"number with many digits":    {value: number, want: json.Number(number)},
		"most digits after a point":  {value: "0." + strings.Repeat("1", 16383), want: json.Number("0." + strings.Repeat("1", 16383))},
		"too many digits":            {value: "0." + strings.Repeat("1", 16384), refusal: numberRefusal},
		"zeros before an exponent":   {value: "1e" + strings.Repeat("0", 600_000) + "5", refusal: metadataFilterDigits},
		"text with spaces and colon": {value: `"a  :  b"`, want: "a  :  b"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, body := range []string{
				`{"filter_metadata":[{"key":"a","op":"eq","value":` + tc.value + `}],"query":"archive"}`,
				`{"query":"archive", "FILTER_METADATA" : [ {"value": ` + tc.value + ` , "op":"eq","key":"a"} ] }`,
			} {
				var req QueryRequest
				err := decodeJSONObject([]byte(body), &req)
				if tc.refusal != "" {
					require.EqualError(t, err, tc.refusal)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, metadataFilter{{Key: "a", Op: domain.MetadataEqual, Value: tc.want}}, req.FilterMetadata)
				require.Equal(t, "archive", req.Query)
			}
		})
	}
}
