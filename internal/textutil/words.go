package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Words splits a text into its words, in lower case and in the order of the text.
// A word is a run of letters and digits with their combining marks. A mark alone, such
// as the one that colors an emoji, is no word. A dot or comma between two digits
// belongs to the number, so "1,234.5" is one word. Everything else separates words,
// also a hyphen, an apostrophe and an underscore. No rule depends on a language:
// accents stay, and no word is left out or shortened.
//
// Chinese, Japanese, Thai and other scripts without spaces between words separate
// words too, because a whole sentence would otherwise count as one word. unspaced
// reports that the text has letters of such a script, which no word contains.
func Words(text string) (words []string, unspaced bool) {
	// Lower case first: some letters compose with a mark only in lower case.
	text = norm.NFC.String(strings.ToLower(text))
	start, before := -1, rune(0)
	for i, r := range text {
		inside := false
		switch {
		case r < utf8.RuneSelf:
			inside = 'a' <= r && r <= 'z' || '0' <= r && r <= '9' ||
				(r == '.' || r == ',') && start >= 0 && unicode.IsDigit(before) && startsWithDigit(text[i+1:])
		case isWithoutSpaces(r):
			unspaced = true
		default:
			inside = unicode.In(r, unicode.L, unicode.N) || start >= 0 && unicode.Is(unicode.M, r)
		}
		switch {
		case inside && start < 0:
			start = i
		case !inside && start >= 0:
			words, start = append(words, text[start:i]), -1
		}
		before = r
	}
	if start >= 0 {
		words = append(words, text[start:])
	}
	return words, unspaced
}

func startsWithDigit(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsDigit(r) && !isWithoutSpaces(r)
}

// kanaMarks are letters and marks that Unicode assigns to no script, because
// Hiragana and Katakana share them.
var kanaMarks = &unicode.RangeTable{R16: []unicode.Range16{
	{Lo: 0x3031, Hi: 0x3035, Stride: 1}, {Lo: 0x3099, Hi: 0x309C, Stride: 1}, {Lo: 0x30FC, Hi: 0x30FC, Stride: 1},
	{Lo: 0xFF70, Hi: 0xFF70, Stride: 1}, {Lo: 0xFF9E, Hi: 0xFF9F, Stride: 1},
}}

// isWithoutSpaces reports whether r belongs to a script that puts no space between words.
func isWithoutSpaces(r rune) bool {
	// Thai, the lowest of these blocks, starts at U+0E00.
	return r >= 0x0E00 && unicode.In(r, kanaMarks, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Bopomofo,
		unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar, unicode.Tibetan,
		unicode.Tai_Le, unicode.New_Tai_Lue, unicode.Tai_Tham, unicode.Tai_Viet, unicode.Javanese, unicode.Balinese)
}
