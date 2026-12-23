package textutil

import "unicode"

// IsDenseScript reports whether r belongs to a script whose characters each cost a
// model about one token: Han, Kana, Hangul, Thai, Lao, Khmer, Myanmar or
// Tibetan. Every token estimate counts them this way.
func IsDenseScript(r rune) bool {
	// Thai, the lowest of these blocks, starts at U+0E00.
	if r < 0x0E00 {
		return false
	}
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul,
		unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar, unicode.Tibetan)
}
