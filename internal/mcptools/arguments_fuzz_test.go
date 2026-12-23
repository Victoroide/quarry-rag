package mcptools

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

func FuzzIsIntegralDecimal(f *testing.F) {
	for _, seed := range []string{
		"0", "-0", "2.0", "2e0", "20E-1", "1.5e1", "1e+2", "0e-99999999999999999999",
		"2.5", "99.99999999999999999999", "100.00000000000000001", "1e-400", "15e-1",
		"1.000000000000000000000000001e29", "1e-99999999999999999999", "1e400",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 512 || !json.Valid([]byte(s)) {
			return
		}
		var number json.Number
		if err := json.Unmarshal([]byte(s), &number); err != nil {
			return // not a JSON number
		}
		if exponentMagnitude(s) > 10000 {
			return
		}
		rat, ok := new(big.Rat).SetString(s)
		if !ok {
			return
		}
		if got := isIntegralDecimal(s); got != rat.IsInt() {
			t.Fatalf("isIntegralDecimal(%q) = %v, exact value integral = %v", s, got, rat.IsInt())
		}
	})
}

// exponentMagnitude returns the absolute exponent of a JSON number, or the
// maximum int when the exponent text is too long to parse.
func exponentMagnitude(s string) int {
	idx := strings.IndexAny(s, "eE")
	if idx < 0 {
		return 0
	}
	text := strings.TrimLeft(s[idx+1:], "+-")
	if len(text) > 6 {
		return int(^uint(0) >> 1)
	}
	n := 0
	for _, c := range text {
		n = n*10 + int(c-'0')
	}
	return n
}
