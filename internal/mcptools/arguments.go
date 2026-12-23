package mcptools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxExactInteger is the largest magnitude below which every integer has an
// exact float64 representation.
const maxExactInteger = 1 << 53

// integerArgumentNames maps a tool name to the sorted names of the top-level
// arguments that its input schema declares as integers.
type integerArgumentNames map[string][]string

// record replaces the integer arguments recorded for tool with the top-level
// integer properties of schema. It must be called only while the server is
// being built, before any session reads the map.
func (n integerArgumentNames) record(tool string, schema *jsonschema.Schema) {
	var names []string
	if schema != nil {
		for name, property := range schema.Properties {
			if property != nil && (property.Type == "integer" || slices.Contains(property.Types, "integer")) {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		delete(n, tool)
		return
	}
	slices.Sort(names)
	n[tool] = names
}

// integerArguments rejects a fractional value for an argument that the tool's
// input schema declares as an integer, and rewrites each number with no
// fractional part, such as 2.0 or 2e0, to its integer form. JSON Schema
// validates numbers as float64, so it accepts a decimal such as
// 100.00000000000000001 that the Go int decoder then rejects with a message
// that names Go types. It also counts 2.0 as an integer, but encoding/json
// decodes only the integer form into a Go int.
func integerArguments(integers integerArgumentNames) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			call, ok := req.(*mcp.CallToolRequest)
			if !ok || call.Params == nil || len(call.Params.Arguments) == 0 {
				return next(ctx, method, req)
			}
			value, ok := decodeArguments(call.Params.Arguments)
			if !ok {
				return next(ctx, method, req) // the SDK reports the malformed arguments
			}
			if name, found := fractionalArgument(value, integers[call.Params.Name]); found {
				return fractionalArgumentResult(name), nil
			}
			if rewritten, changed := canonicalIntegers(value); changed {
				call.Params.Arguments = rewritten
			}
			return next(ctx, method, req)
		}
	}
}

// decodeArguments decodes tool arguments with numbers kept as their text. It
// reports false for malformed arguments and for trailing tokens, which the SDK
// rejects.
func decodeArguments(data json.RawMessage) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil, false
	}
	var trailing any
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return nil, false
	}
	return value, true
}

// canonicalIntegers rewrites every number with no fractional part in a decoded
// value to its integer form and returns the encoded value. It reports false
// when nothing changed or the value cannot be encoded.
func canonicalIntegers(value any) (json.RawMessage, bool) {
	value, changed := rewriteIntegers(value)
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	return out, true
}

// fractionalArgument returns the first of names whose value in a decoded
// arguments object is a number with a fractional part. Values of any other
// type are left to the schema.
func fractionalArgument(value any, names []string) (string, bool) {
	arguments, ok := value.(map[string]any)
	if !ok {
		return "", false
	}
	for _, name := range names {
		if number, ok := arguments[name].(json.Number); ok && !isIntegralDecimal(string(number)) {
			return name, true
		}
	}
	return "", false
}

var jsonPointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// fractionalArgumentMessage mirrors the SDK's argument validation messages. It
// names the argument and omits the value, whose text can be arbitrarily long.
func fractionalArgumentMessage(name string) string {
	return `validating "arguments": validating root: validating /properties/` + jsonPointerEscaper.Replace(name) + `: type: value has a fractional part, want "integer"`
}

func fractionalArgumentResult(name string) *mcp.CallToolResult {
	var result mcp.CallToolResult
	result.SetError(errors.New(fractionalArgumentMessage(name)))
	return &result
}

func rewriteIntegers(value any) (any, bool) {
	switch v := value.(type) {
	case json.Number:
		raw := string(v)
		if _, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return v, false
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f != math.Trunc(f) || math.Abs(f) >= maxExactInteger || !isIntegralDecimal(raw) {
			return v, false
		}
		return json.Number(strconv.FormatInt(int64(f), 10)), true
	case map[string]any:
		changed := false
		for key, item := range v {
			if rewritten, itemChanged := rewriteIntegers(item); itemChanged {
				v[key], changed = rewritten, true
			}
		}
		return v, changed
	case []any:
		changed := false
		for i, item := range v {
			if rewritten, itemChanged := rewriteIntegers(item); itemChanged {
				v[i], changed = rewritten, true
			}
		}
		return v, changed
	default:
		return v, false
	}
}

// isIntegralDecimal reports whether the exact decimal value of a JSON number
// has no fractional part. It does not convert to float64.
func isIntegralDecimal(s string) bool {
	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		text := s[idx+1:]
		parsed, err := strconv.ParseInt(text, 10, 64)
		switch {
		case err == nil:
			exp = parsed
		case !errors.Is(err, strconv.ErrRange):
			return false
		case strings.HasPrefix(text, "-"):
			return isZeroMantissa(mantissa) // below int64: any non-zero digit leaves a fraction
		default:
			return true // above int64: every digit is shifted into the integer part
		}
	}
	mantissa = strings.TrimPrefix(mantissa, "-")
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	if idx := strings.LastIndexFunc(fracPart, func(r rune) bool { return r != '0' }); idx >= 0 {
		return exp >= int64(idx+1)
	}
	idx := strings.LastIndexFunc(intPart, func(r rune) bool { return r != '0' })
	if idx < 0 {
		return true
	}
	trailingZeros := int64(len(intPart) - 1 - idx)
	return exp >= -trailingZeros
}

func isZeroMantissa(mantissa string) bool {
	for i := range len(mantissa) {
		if mantissa[i] >= '1' && mantissa[i] <= '9' {
			return false
		}
	}
	return true
}
