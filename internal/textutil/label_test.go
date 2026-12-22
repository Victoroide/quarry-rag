package textutil

import (
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

func TestNormalizeLabelRefusesALongLabelBeforeNormalization(t *testing.T) {
	label := strings.Repeat("e\u0301", 20<<20/3)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := NormalizeLabel(label)
	runtime.ReadMemStats(&after)
	require.EqualError(t, err, "exceeds maximum length of 128 bytes")
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10))
}

func TestNormalizeLabelMeasuresTheNormalizedLabel(t *testing.T) {
	// Seven bytes that NFC joins into the two bytes of U+0390, the largest reduction.
	const long, short = "\u1fbe\u0308\u0301", "\u0390"
	for name, tc := range map[string]struct {
		label, want string
		refused     bool
	}{
		"at the limit":                {label: strings.Repeat("a", 128), want: strings.Repeat("a", 128)},
		"over the limit":              {label: strings.Repeat("a", 129), refused: true},
		"largest reduction":           {label: strings.Repeat(long, 64), want: strings.Repeat(short, 64)},
		"largest reduction, too long": {label: strings.Repeat(long, 65), refused: true},
		"white space does not count":  {label: strings.Repeat(" ", 10_000) + "archive" + strings.Repeat("\n", 10_000), want: "archive"},
		"decomposed Hangul":           {label: strings.Repeat("\u1112\u1161\u11ab", 42), want: strings.Repeat("\ud55c", 42)},
		"decomposed Hangul, too long": {label: strings.Repeat("\u1112\u1161\u11ab", 43), refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := NormalizeLabel(tc.label)
			if tc.refused {
				require.EqualError(t, err, "exceeds maximum length of 128 bytes")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// Normalization shortens no text by a factor of four, so the raw limit refuses
// no label that fits once it is normalized. Each element of a decomposition
// counts with its longest spelling as one code point.
func TestRawLabelLimitCoversEveryCodePoint(t *testing.T) {
	longest := map[rune]int{}
	decompositions := func(visit func(char, decomposed string)) {
		for r := range rune(utf8.MaxRune + 1) {
			if utf8.ValidRune(r) {
				visit(string(r), norm.NFD.String(string(r)))
			}
		}
	}
	decompositions(func(char, decomposed string) {
		if element, size := utf8.DecodeRuneInString(decomposed); size == len(decomposed) {
			longest[element] = max(longest[element], len(char))
		}
	})
	decompositions(func(char, decomposed string) {
		size := 0
		for _, element := range decomposed {
			size += longest[element]
		}
		if len(char) > size {
			t.Errorf("%U is longer than its parts", []rune(char))
		}
		if norm.NFC.IsNormalString(char) && size > maxRawLabelBytes/maxLabelBytes*len(char) {
			t.Errorf("%U can have %d bytes before normalization", []rune(char), size)
		}
	})
}
