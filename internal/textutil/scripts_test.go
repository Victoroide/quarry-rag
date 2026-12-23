package textutil

import (
	"testing"
	"unicode"
)

func TestDenseScripts(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		want := unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul,
			unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar, unicode.Tibetan)
		if got := IsDenseScript(r); got != want {
			t.Fatalf("U+%04X: dense = %t, want %t", r, got, want)
		}
	}
}
