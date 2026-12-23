package extractor

import (
	"cmp"
	"strings"
	"unicode/utf8"
)

// wordFont is what matters about a font of a Word file: whether it draws signs in
// place of letters. Times New Roman is the font of a script that names none.
type wordFont uint8

const (
	wordFontUnset wordFont = iota
	wordFontOther
	wordFontTimes
	wordFontSymbol
	wordFontWingdings
)

func wordFontNamed(name string) wordFont {
	font, known := wordFontOther, ""
	switch len(name) {
	case len("Symbol"):
		font, known = wordFontSymbol, "Symbol"
	case len("Wingdings"):
		font, known = wordFontWingdings, "Wingdings"
	case len("Times New Roman"):
		font, known = wordFontTimes, "Times New Roman"
	}
	if !strings.EqualFold(name, known) {
		return wordFontOther
	}
	return font
}

// isSymbol reports whether the font draws signs in place of letters.
func (font wordFont) isSymbol() bool { return font >= wordFontSymbol }

// character returns the character that a symbol font draws for a code.
func (font wordFont) character(code byte) rune {
	var character rune
	switch font {
	case wordFontSymbol:
		character = symbolCharacters[code]
	case wordFontWingdings:
		character = wingdingsCharacters[code]
	}
	if character == 0 {
		return wordUnknownSymbol
	}
	return character
}

// wordHint is the script of characters that several scripts share.
type wordHint uint8

const (
	wordHintUnset wordHint = iota
	wordHintDefault
	wordHintEastAsian
	wordHintComplex
)

// wordRunFonts holds the fonts that a run or a style names for each script, and the
// properties that choose between them. The zero value names none.
type wordRunFonts struct {
	ascii, hAnsi, eastAsia, cs wordFont
	hint                       wordHint
	rtl, complex               docxToggle
}

// wordUnknownFonts stands for fonts that cannot be read. It keeps text as stored.
var wordUnknownFonts = wordRunFonts{ascii: wordFontOther, hAnsi: wordFontOther, eastAsia: wordFontOther, cs: wordFontOther}

// nameSymbol reports whether one of the fonts is a symbol font.
func (fonts wordRunFonts) nameSymbol() bool {
	return fonts.ascii.isSymbol() || fonts.hAnsi.isSymbol() || fonts.eastAsia.isSymbol() || fonts.cs.isSymbol()
}

// over returns the fonts with the unset properties taken from base.
func (fonts wordRunFonts) over(base wordRunFonts) wordRunFonts {
	return wordRunFonts{
		ascii:    cmp.Or(fonts.ascii, base.ascii),
		hAnsi:    cmp.Or(fonts.hAnsi, base.hAnsi),
		eastAsia: cmp.Or(fonts.eastAsia, base.eastAsia),
		cs:       cmp.Or(fonts.cs, base.cs),
		hint:     cmp.Or(fonts.hint, base.hint),
		rtl:      cmp.Or(fonts.rtl, base.rtl),
		complex:  cmp.Or(fonts.complex, base.complex),
	}
}

// underTables returns the fonts of the document defaults for text that a table style
// can change. Table styles are not read, so a symbol font is not certain there.
func (fonts wordRunFonts) underTables() wordRunFonts {
	for _, font := range []*wordFont{&fonts.ascii, &fonts.hAnsi, &fonts.eastAsia, &fonts.cs} {
		if font.isSymbol() {
			*font = wordFontOther
		}
	}
	return fonts
}

// wordSymbolFonts holds the symbol fonts that draw the basic letters and the private
// characters of a run. An unset font is not a symbol font, or it is not certain.
type wordSymbolFonts struct{ ascii, private wordFont }

// symbols chooses the font of each kind of character as Word does, by section
// 2.1.88 of "Office Implementation Information for ISO/IEC 29500 Standards Support".
func (fonts wordRunFonts) symbols() wordSymbolFonts {
	chosen := wordSymbolFonts{ascii: fonts.ascii, private: fonts.hAnsi}
	switch {
	case fonts.rtl == docxToggleOn || fonts.complex == docxToggleOn:
		chosen = wordSymbolFonts{ascii: fonts.cs, private: fonts.cs}
	case fonts.hint == wordHintEastAsian:
		sameLatin := fonts.ascii == fonts.hAnsi
		if !sameLatin || fonts.eastAsia != wordFontUnset && fonts.eastAsia != wordFontTimes {
			chosen.private = fonts.eastAsia
		}
	case fonts.hint == wordHintComplex && fonts.cs != fonts.hAnsi:
		// The section does not say what this hint does, so both fonts must agree.
		chosen.private = wordFontUnset
	}
	if !chosen.ascii.isSymbol() {
		chosen.ascii = wordFontUnset
	}
	if !chosen.private.isSymbol() {
		chosen.private = wordFontUnset
	}
	return chosen
}

// character returns the character that the run shows for a stored one. The signs of a
// symbol font are stored as basic letters or as private characters from F000. A
// letter above the basic ones stays, because some programs store the sign itself
// there, such as the multiplication sign.
func (fonts wordSymbolFonts) character(stored rune) rune {
	font := wordFontUnset
	switch {
	case stored > 0x20 && stored < 0x7F:
		font = fonts.ascii
	case stored >= 0xF000 && stored <= 0xF0FF:
		font = fonts.private
	}
	if font == wordFontUnset {
		return stored
	}
	return font.character(byte(stored & 0xFF))
}

// shown returns the characters that the run shows for its text. used is the size of the
// text before it, for the text limit.
func (fonts wordSymbolFonts) shown(text []byte, used int) ([]byte, error) {
	var shown []byte
	for len(text) > 0 {
		stored, size := utf8.DecodeRune(text)
		text = text[size:]
		shown = utf8.AppendRune(shown, fonts.character(stored))
		if err := checkTextLimit(used + len(shown)); err != nil {
			return nil, err
		}
	}
	return shown, nil
}
