package llm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEstimateTokens(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       int
	}{
		{"empty", "", 0},
		{"below one token", "abc", 0},
		{"English", "The archive opens at nine.", 6},
		{"Spanish", "El archivo abre a las nueve.", 7},
		{"Arabic, Hebrew, Hindi, Greek and Cyrillic", "العربية עברית हिन्दी Ελληνικά Кириллица", 9},
		{"bytes that are not UTF-8", "\xff\xfe\xfd\xfc", 1},
		{"dense scripts", "漢あア한กກកကཀ", 9},
		{"Chinese with digits", "金额为123456元。", 5},
		{"four other characters across dense ones", "a界b界c界d", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, EstimateTokens(tc.text))
		})
	}
}

// The search for the end of an excerpt stops at the first character that does
// not fit, so the count may never fall.
func TestTokenEstimateNeverFalls(t *testing.T) {
	text := strings.Repeat("ab界 क한\n", 20)
	var estimate TokenEstimate
	read := ""
	for _, r := range text {
		before := estimate.Count()
		estimate.Add(r)
		read += string(r)
		require.GreaterOrEqual(t, estimate.Count(), before)
		require.Equal(t, EstimateTokens(read), estimate.Count())
	}
}
