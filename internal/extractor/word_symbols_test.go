package extractor

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func docxSymbol(font, code string) string {
	return `<w:r><w:sym w:font="` + font + `" w:char="` + code + `"/></w:r>`
}

// Fonts of docFontTable, by their index.
const (
	docFontTimes = iota
	docFontSymbol
	docFontWingdings
	docFontWebdings
	docFontMissing
)

// docFontTable is a SttbfFfn with the fonts above. One font also has an
// alternative name.
func docFontTable(t testing.TB) []byte {
	t.Helper()
	names := []string{"Times New Roman", "Symbol", "Wingdings\x00Symbol", "Webdings"}
	table := binary.LittleEndian.AppendUint16(nil, uint16(len(names)&0xff))
	table = append(table, 0, 0)
	for _, name := range names {
		font := append(make([]byte, 39), docUnicodePiece(name+"\x00").data...)
		require.Less(t, len(font), 256)
		table = append(append(table, byte(len(font)&0xff)), font...)
	}
	return table
}

func docSymbol(font, code uint16, more ...byte) docRun {
	modifiers := []byte{0x09, 0x6A}
	modifiers = binary.LittleEndian.AppendUint16(modifiers, font)
	modifiers = binary.LittleEndian.AppendUint16(modifiers, code)
	return docRun{text: "(", modifiers: append(append(modifiers, 0x55, 0x08, 1), more...)}
}

func extractDOCWithFonts(t testing.TB, fonts []byte, runs ...docRun) (string, error) {
	t.Helper()
	word, table := docRunStreams(t, runs...)
	return extractDOCStreams(t, word, appendDOCFixtureTable(t, word, table, 15, fonts))
}

func TestDOCXSymbolsAreText(t *testing.T) {
	r, sup, p, sym := docxScriptText, docxSup, docxScriptParagraph, docxSymbol
	raised := func(font, code string) string {
		return `<w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:sym w:font="` + font + `" w:char="` + code + `"/></w:r>`
	}
	checkDOCXScriptRows(t, []docxScriptRow{
		{"unit", p(r("The daily dose is 5 "), sym("Symbol", "F06D"), r("g of the active substance.")), "The daily dose is 5 μg of the active substance."},
		{"comparison", p(r("when the hemoglobin is "), sym("Symbol", "F0A3"), r(" 7 g/dl")), "when the hemoglobin is ≤ 7 g/dl"},
		{"tolerance", p(r("The tolerance is "), sym("Symbol", "F0B1"), r("5 mm at 20 "), sym("Symbol", "F0B0"), r("C")), "The tolerance is ±5 mm at 20 °C"},
		{"table row", docxTableXML(docxRowXML(docxTextCellXML("Single sign-on"), docxCellXML(p(sym("Wingdings", "F0FB"))), docxCellXML(p(sym("Wingdings", "F0FC"))))), "Single sign-on\t🗶\t✓"},
		{"code without the prefix", p(r("5 "), sym("Symbol", "006D"), r("g")), "5 μg"},
		{"lower case code and font", p(r("5 "), sym("symbol", "f06d"), r("g")), "5 μg"},
		{"Unicode code of another font", p(sym("MS Gothic", "2612"), r(" Yes")), "☒ Yes"},
		{"unknown code", p(r("a "), sym("Symbol", "F07F"), r(" b")), "a \uFFFD b"},
		{"unknown font", p(r("a "), sym("Webdings", "F061"), r(" b")), "a \uFFFD b"},
		{"invalid code", p(r("a "), sym("Symbol", "mu"), r(" b "), sym("Symbol", ""), r(" c")), "a \uFFFD b \uFFFD c"},
		{"private code", p(r("a "), sym("Symbol", "E123"), r(" b "), sym("Symbol", "D800"), r(" c")), "a \uFFFD b \uFFFD c"},
		{"symbol alone", p(sym("Wingdings", "F0E0")), "🡪"},

		{"tracked deletion", p(r("5 "), `<w:del w:id="1" w:author="a">`+sym("Symbol", "F06D")+`</w:del>`, r("g")), "5 g"},
		{"tracked insertion", p(r("5 "), `<w:ins w:id="1" w:author="a">`+sym("Symbol", "F06D")+`</w:ins>`, r("g")), "5 μg"},
		{"before raised digits", p(r("10"), sup("3"), sym("Symbol", "F06D"), r("g")), "10^3μg"},
		{"after a symbol", p(sym("Symbol", "F06D"), sup("2")), "μ^2"},
		{"raised sign", p(r("10"), raised("Symbol", "F02D"), sup("3"), r(" m")), "10^−3 m"},
		{"raised degree", p(r("20"), raised("Symbol", "F0B0"), r("C")), "20°C"},
		{"raised digit", p(r("10"), raised("Symbol", "F032"), r("5")), "10^2 5"},
		{"digit after an equation", p(`<m:oMath>`+docxMathElement("f", docxMathElement("num", docxMathRun("1")), docxMathElement("den", docxMathRun("2")))+`</m:oMath>`, sym("Symbol", "F033")), "1/2 3"},
		{"in an equation run", p(`<m:oMath>` + docxMathElement("f", docxMathElement("num", docxMathRun("x")), docxMathElement("den", `<m:r><w:sym w:font="Symbol" w:char="F070"/></m:r>`)) + `</m:oMath>`), "x/π"},
	})
}

func TestDOCSymbolsAreText(t *testing.T) {
	r, sup, sym := docText, docSup, docSymbol
	for _, row := range []docScriptRow{
		{"unit", []docRun{r("The daily dose is 5 "), sym(docFontSymbol, 0xF06D), r("g of the active substance.")}, "The daily dose is 5 μg of the active substance."},
		{"comparison", []docRun{r("when the hemoglobin is "), sym(docFontSymbol, 0xF0A3), r(" 7 g/dl")}, "when the hemoglobin is ≤ 7 g/dl"},
		{"tolerance", []docRun{r("The tolerance is "), sym(docFontSymbol, 0xF0B1), r("5 mm at 20 "), sym(docFontSymbol, 0xF0B0), r("C")}, "The tolerance is ±5 mm at 20 °C"},
		{"table row", []docRun{r("Single sign-on\x07"), sym(docFontWingdings, 0xF0FB), r("\x07"), sym(docFontWingdings, 0xF0FC), r("\x07\x07End")}, "Single sign-on\t🗶\t✓\t\tEnd"},
		{"code without the prefix", []docRun{r("5 "), sym(docFontSymbol, 0x006D), r("g")}, "5 μg"},
		{"sixteen-bit text", []docRun{r("5 "), docWide(sym(docFontSymbol, 0xF06D)), r("g")}, "5 μg"},
		{"unknown code", []docRun{r("a "), sym(docFontSymbol, 0xF07F), r(" b")}, "a \uFFFD b"},
		{"unknown font", []docRun{r("a "), sym(docFontWebdings, 0xF061), r(" b")}, "a \uFFFD b"},
		{"font outside the table", []docRun{r("a "), sym(docFontMissing, 0xF061), r(" b")}, "a \uFFFD b"},
		{"Unicode code of another font", []docRun{sym(docFontTimes, 0x2612), r(" Yes")}, "☒ Yes"},
		{"typed bracket", []docRun{r("f(x) and ("), sym(docFontSymbol, 0xF061), r(")")}, "f(x) and (α)"},

		{"tracked deletion", []docRun{r("5 "), sym(docFontSymbol, 0xF06D, 0x00, 0x08, 1), r("g")}, "5 g"},
		{"before raised digits", []docRun{r("10"), sup("3"), sym(docFontSymbol, 0xF06D), r("g")}, "10^3μg"},
		{"raised sign", []docRun{r("10"), sym(docFontSymbol, 0xF02D, 0x48, 0x2A, 1), sup("3"), r(" m")}, "10^−3 m"},
	} {
		t.Run(row.name, func(t *testing.T) {
			got, err := extractDOCWithFonts(t, docFontTable(t), row.runs...)
			require.NoError(t, err)
			require.Equal(t, row.want, got)
		})
	}
}

// A font table that cannot be read leaves the placeholder and never fails the
// document.
func TestDOCSymbolsWithoutFontTable(t *testing.T) {
	fonts := docFontTable(t)
	for name, table := range map[string][]byte{
		"none":                nil,
		"header only":         fonts[:4],
		"cut inside a font":   fonts[:60],
		"font without a name": {1, 0, 0, 0, 39},
		"extended strings":    append([]byte{0xff, 0xff}, fonts...),
		"unexpected extra":    append([]byte{4, 0, 2, 0}, fonts[4:]...),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := extractDOCWithFonts(t, table, docText("The daily dose is 5 "), docSymbol(docFontWingdings, 0xF0FC), docText("g"))
			require.NoError(t, err)
			require.Equal(t, "The daily dose is 5 \uFFFDg", got)
		})
	}
}

// Files that differ only in a symbol must not have the same text, because the
// text decides whether an upload is a repetition.
func TestWordSymbolChangesTheText(t *testing.T) {
	texts := map[string]bool{}
	for _, code := range []string{"F0A3", "F0B3", "F07F"} {
		got, err := extractDOCXBody(t, docxScriptParagraph(docxScriptText("Treat when the value is "), docxSymbol("Symbol", code), docxScriptText(" 7 g/dl")))
		require.NoError(t, err)
		texts[got] = true
	}
	for _, code := range []uint16{0xF0A3, 0xF0B3, 0xF07F} {
		got, err := extractDOCWithFonts(t, docFontTable(t), docText("Treat when the value is "), docSymbol(docFontSymbol, code), docText(" 7 g/dl"))
		require.NoError(t, err)
		require.True(t, texts[got], "both formats must give the same text, got %q", got)
	}
	require.Len(t, texts, 3)
}

func TestWordSymbolsShareTextLimit(t *testing.T) {
	const symbols = 4
	fill := strings.Repeat("a", domain.MaxContentBytes-symbols*len("≤"))
	for _, extra := range []string{"", "a"} {
		docx := docxScriptText(fill+extra) + strings.Repeat(docxSymbol("Symbol", "F0A3"), symbols)
		got, err := extractDOCXBody(t, docxScriptParagraph(docx))
		checkSymbolLimit(t, extra == "", got, err)

		runs := []docRun{docText(fill + extra)}
		for range symbols {
			runs = append(runs, docSymbol(docFontSymbol, 0xF0A3))
		}
		got, err = extractDOCWithFonts(t, docFontTable(t), runs...)
		checkSymbolLimit(t, extra == "", got, err)
	}
}

func checkSymbolLimit(t *testing.T, fits bool, got string, err error) {
	t.Helper()
	if !fits {
		require.ErrorIs(t, err, ErrContentTooLarge)
		return
	}
	require.NoError(t, err)
	require.Len(t, got, domain.MaxContentBytes)
	require.True(t, strings.HasSuffix(got, "a≤≤≤≤"))
}

// The characters come from published tables. This checks one code of each part
// and that no code gives a character that a reader cannot see.
func TestWordSymbolTables(t *testing.T) {
	for _, tc := range []struct {
		font  string
		codes []uint16
		want  string
	}{
		{"Symbol", []uint16{0x20, 0x2D, 0x41, 0x44, 0x57, 0x61, 0x6D, 0x7E, 0xA3, 0xAE, 0xB0, 0xB1, 0xB3, 0xB4, 0xB9, 0xD2, 0xE1, 0xE5, 0xF1, 0xFE}, " −ΑΔΩαμ∼≤→°±≥×≠®⟨∑⟩⎭"},
		{"Wingdings", []uint16{0x20, 0x21, 0x28, 0x4A, 0x6E, 0x6F, 0x81, 0x9F, 0xA8, 0xDF, 0xE0, 0xE8, 0xF0, 0xFB, 0xFC, 0xFD, 0xFE}, " 🖉🕿☺◼🞏➀•🞎🡨🡪🡺⇨🗶✓🗷🗹"},
	} {
		var got strings.Builder
		for _, code := range tc.codes {
			require.Equal(t, wordSymbol(tc.font, code), wordSymbol(tc.font, 0xF000|code))
			got.WriteRune(wordSymbol(tc.font, code))
		}
		require.Equal(t, tc.want, got.String())

		unknown := 0
		for code := range uint16(256) {
			character := wordSymbol(tc.font, code)
			if character == wordUnknownSymbol {
				unknown++
			}
			require.True(t, unicode.IsGraphic(character) && !unicode.Is(unicode.Co, character), "%s %02X gives %U", tc.font, code, character)
		}
		require.Less(t, unknown, 256-180, tc.font)
	}
}
