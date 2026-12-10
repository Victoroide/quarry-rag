package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxExactInteger is the largest magnitude below which every integer has an
// exact float64 representation.
const maxExactInteger = 1 << 53

// integerArguments rewrites tools/call arguments so that each number with
// no fractional part, such as 2.0 or 2e0, uses its integer form. JSON Schema
// counts those numbers as integers, but encoding/json decodes only the integer
// form into a Go int.
func integerArguments(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil && len(call.Params.Arguments) > 0 {
			if rewritten, changed := canonicalIntegers(call.Params.Arguments); changed {
				call.Params.Arguments = rewritten
			}
		}
		return next(ctx, method, req)
	}
}

func canonicalIntegers(data json.RawMessage) (json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return data, false // the SDK reports the malformed arguments
	}
	var trailing any
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return data, false // reject trailing tokens instead of dropping them
	}
	value, changed := rewriteIntegers(value)
	if !changed {
		return data, false
	}
	out, err := json.Marshal(value)
	if err != nil {
		return data, false
	}
	return out, true
}

func rewriteIntegers(value any) (any, bool) {
	switch v := value.(type) {
	case json.Number:
		raw := string(v)
		if _, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return v, false
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f != math.Trunc(f) || math.Abs(f) >= maxExactInteger || !hasNoFractionalDigits(raw) {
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

func hasNoFractionalDigits(s string) bool {
	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		parsed, err := strconv.ParseInt(s[idx+1:], 10, 64)
		if err != nil {
			return isZeroMantissa(mantissa)
		}
		exp = parsed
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
