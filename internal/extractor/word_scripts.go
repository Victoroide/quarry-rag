package extractor

import (
	"strings"
	"unicode"
)

// wordAlign is the vertical alignment of a Word run, read from the run's own
// properties.
type wordAlign uint8

const (
	wordBaseline wordAlign = iota
	wordSuperscript
	wordSubscript
)

// scriptMark returns the mark that precedes text in align whose first rune is
// first, after the visible rune last (zero at a paragraph start), or zero for
// none. A superscript that starts with a digit or sign is preceded by ^ after
// any visible character, and such a subscript by _ only after a digit, as in
// 10^2, m^2, 30.^1 and 1010_2, while H2O, 1st and 2e keep their written form,
// and the superscript of an equation already has its ^.
func scriptMark(align wordAlign, last, first rune) byte {
	if align == wordBaseline || !unicode.IsDigit(first) && !strings.ContainsRune("+-−±", first) {
		return 0
	}
	if last == 0 || last == '^' || unicode.IsSpace(last) || align == wordSubscript && !unicode.IsDigit(last) {
		return 0
	}
	if align == wordSubscript {
		return '_'
	}
	return '^'
}
