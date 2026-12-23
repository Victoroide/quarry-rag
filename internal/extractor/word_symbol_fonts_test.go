package extractor

import (
	"bytes"
	"encoding/binary"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

// docxInFont is a run whose Latin text has a font, as Word stores it.
func docxInFont(font, text string) string {
	return docxFormatted(`<w:rFonts w:ascii="`+font+`" w:hAnsi="`+font+`"/>`, text)
}

func TestDOCXTextInSymbolFont(t *testing.T) {
	r, in, p := docxScriptText, docxInFont, docxScriptParagraph
	fonts := func(attributes, text string) string { return docxFormatted(`<w:rFonts `+attributes+`/>`, text) }
	const both = `w:ascii="Symbol" w:hAnsi="Symbol"`
	checkDOCXScriptRows(t, []docxScriptRow{
		{"letter", p(r("Give 5 "), in("Symbol", "m"), r("g once a day.")), "Give 5 μg once a day."},
		{"private character", p(r("Give 5 "), in("Symbol", "\uF06D"), r("g once a day.")), "Give 5 μg once a day."},
		{"other fonts", p(r("Give 5 m"), in("Arial", "m"), in("Symbola", "m"), in("Webdings", "a\uF061")), "Give 5 mmma\uF061"},
		{"whole phrase", p(in("Symbol", "a = 5 \uF0B1 0.1 \uF0A3 b")), "α = 5 ± 0.1 ≤ β"},
		{"font name in lower case", p(in("symbol", "m")), "μ"},
		{"pictures", p(in("Wingdings", "J \uF0FC")), "☺ ✓"},
		{"signs that other programs store as themselves", p(in("Symbol", "2 × 3 ± 1, ¬ £")), "2 × 3 ± 1, ¬ £"},
		{"characters without a sign", p(r("a"), in("Symbol", "`\uF07F\uF001"), r("b")), "a\uFFFD\uFFFD\uFFFDb"},
		{"characters that the font does not have", p(in("Symbol", "μ ≤ € … 世 😀 \uE123")), "μ ≤ € … 世 😀 \uE123"},
		{"spaces and soft hyphens", p(in("Symbol", "a\u00A0b\u00ADg")), "α\u00A0β\u00ADγ"},

		{"font of the basic letters only", p(fonts(`w:ascii="Symbol"`, "m\uF06D")), "μ\uF06D"},
		{"font of the other letters only", p(fonts(`w:hAnsi="Symbol"`, "m\uF06D")), "mμ"},
		{"font of other scripts only", p(fonts(`w:eastAsia="Symbol" w:cs="Symbol"`, "m\uF06D")), "m\uF06D"},
		{"theme font beside the font", p(fonts(both+` w:asciiTheme="minorHAnsi" w:hAnsiTheme="minorHAnsi"`, "m\uF06D")), "m\uF06D"},
		{"theme font of other scripts", p(fonts(both+` w:eastAsiaTheme="minorEastAsia" w:cstheme="minorBidi"`, "m\uF06D")), "μμ"},

		{"complex script", p(docxFormatted(`<w:rFonts `+both+` w:cs="Arial"/><w:cs/>`, "m\uF06D"), docxFormatted(`<w:rFonts w:cs="Symbol"/><w:cs/>`, "m\uF06D")), "m\uF06Dμμ"},
		{"complex script off", p(docxFormatted(`<w:rFonts `+both+`/><w:cs w:val="0"/><w:rtl w:val="false"/>`, "m")), "μ"},
		{"right to left", p(docxFormatted(`<w:rFonts `+both+`/><w:rtl/>`, "m\uF06D"), docxFormatted(`<w:rFonts w:cs="Symbol"/><w:rtl/>`, "m")), "m\uF06Dμ"},
		{"East Asian hint", p(fonts(both+` w:eastAsia="SimSun" w:hint="eastAsia"`, "m\uF06D")), "μ\uF06D"},
		{"East Asian hint and theme", p(fonts(both+` w:eastAsiaTheme="minorEastAsia" w:hint="eastAsia"`, "m\uF06D")), "μ\uF06D"},
		{"East Asian hint and the default font", p(fonts(both+` w:hint="eastAsia"`, "m\uF06D"), fonts(both+` w:eastAsia="Times New Roman" w:hint="eastAsia"`, "\uF06D")), "μμμ"},
		{"East Asian hint and two fonts", p(fonts(`w:ascii="Arial" w:hAnsi="Symbol" w:hint="eastAsia"`, "m\uF06D")), "m\uF06D"},
		{"East Asian hint and font", p(fonts(`w:eastAsia="Symbol" w:hint="eastAsia"`, "m\uF06D")), "mμ"},
		{"complex script hint", p(fonts(both+` w:cs="Arial" w:hint="cs"`, "m\uF06D"), fonts(both+` w:cs="Symbol" w:hint="cs"`, "\uF06D")), "μ\uF06Dμ"},
		{"hint of the default", p(fonts(both+` w:eastAsia="SimSun" w:hint="default"`, "m\uF06D")), "μμ"},

		{"fonts before a tracked change", p(docxFormatted(`<w:rPrChange w:id="1" w:author="a"><w:rPr><w:rFonts `+both+`/></w:rPr></w:rPrChange>`, "m")), "m"},
		{"tracked insertion and deletion", p(r("5 "), `<w:ins w:id="1" w:author="a">`+in("Symbol", "m")+`</w:ins><w:del w:id="2" w:author="a">`+in("Symbol", "m")+`</w:del>`, r("g")), "5 μg"},
		{"hidden", p(r("5 "), docxFormatted(`<w:rFonts `+both+`/><w:vanish/>`, "m"), r("g")), "5 g"},
		{"field", p(`<w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:rPr><w:rFonts `+both+`/></w:rPr><w:instrText>REF m</w:instrText></w:r><w:r><w:fldChar w:fldCharType="separate"/></w:r>`, in("Symbol", "m"), `<w:r><w:fldChar w:fldCharType="end"/></w:r>`, r("g")), "μg"},
		{"raised sign", p(r("10"), docxFormatted(`<w:rFonts `+both+`/><w:vertAlign w:val="superscript"/>`, "-3")), "10^−3"},
		{"other content of the run", p(`<w:r><w:rPr><w:rFonts ` + both + `/></w:rPr><w:t>a</w:t><w:tab/><w:t>b</w:t><w:noBreakHyphen/><w:sym w:font="Wingdings" w:char="F0FC"/><w:t>&#x6D;<![CDATA[m]]></w:t></w:r>`), "α\tβ-✓μμ"},
		{"equation", p(`<m:oMath><m:r><w:rPr><w:rFonts ` + both + `/></w:rPr><m:t>m</m:t></m:r></m:oMath>`), "m"},
	})
}

// textutil on macOS wrote testdata/symbol-fonts.doc and testdata/symbol-fonts.docx from
// an HTML file with this paragraph:
//
//	<p>Give 5 <span style="font-family:Symbol">m</span>g or 5 <span style="font-family:Symbol">&#xF06D;</span>g
//	to an area of 2 <span style="font-family:Symbol">&#xD7;</span> 3 mm.
//	Checked: <span style="font-family:Wingdings">&#xF0FC; J</span> by m.</p>
func TestSymbolFontTextMatchesAcrossFormats(t *testing.T) {
	for name, fileType := range map[string]FileType{"symbol-fonts.doc": FileTypeDOC, "symbol-fonts.docx": FileTypeDOCX} {
		t.Run(name, func(t *testing.T) {
			data, err := fs.ReadFile(os.DirFS("testdata"), name)
			require.NoError(t, err)
			got, err := New(fileType).Extract(t.Context(), bytes.NewReader(data))
			require.NoError(t, err)
			require.Equal(t, "Give 5 μg or 5 μg to an area of 2 × 3 mm. Checked: ✓ ☺ by m.", got)
		})
	}
}

// docxFontStyles names symbol fonts in several ways that only the styles part shows.
const docxFontStyles = `
	<w:style w:type="paragraph" w:default="1" w:styleId="Normal"/>
	<w:style w:type="paragraph" w:styleId="Greek"><w:basedOn w:val="Normal"/><w:rPr><w:rFonts w:ascii="Symbol" w:hAnsi="Symbol"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="GreekChild"><w:basedOn w:val="Greek"/><w:rPr><w:b/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="GreekBack"><w:basedOn w:val="Greek"/><w:rPr><w:rFonts w:ascii="Arial" w:hAnsi="Arial"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="GreekTheme"><w:basedOn w:val="Greek"/><w:rPr><w:rFonts w:asciiTheme="minorHAnsi" w:hAnsiTheme="minorHAnsi"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="GreekHalf"><w:basedOn w:val="Greek"/><w:rPr><w:rFonts w:ascii="Arial"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="RightToLeft"><w:rPr><w:rFonts w:cs="Arial"/><w:rtl/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="EastAsian"><w:rPr><w:rFonts w:eastAsia="SimSun" w:hint="eastAsia"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="LoopA"><w:basedOn w:val="LoopB"/><w:rPr><w:rFonts w:ascii="Symbol"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="LoopB"><w:basedOn w:val="LoopA"/></w:style>
	<w:style w:type="character" w:styleId="Sign"><w:rPr><w:rFonts w:ascii="Symbol" w:hAnsi="Symbol"/></w:rPr></w:style>
	<w:style w:type="character" w:styleId="SignChild"><w:basedOn w:val="Sign"/></w:style>
	<w:style w:type="character" w:styleId="Letter"><w:rPr><w:rFonts w:ascii="Arial" w:hAnsi="Arial"/></w:rPr></w:style>
	<w:style w:type="character" w:styleId="OldSign"><w:rPr><w:rPrChange w:id="1" w:author="a"><w:rPr><w:rFonts w:ascii="Symbol"/></w:rPr></w:rPrChange></w:rPr></w:style>`

const docxFontDefaults = `<w:docDefaults><w:rPrDefault><w:rPr><w:rFonts w:ascii="Symbol" w:hAnsi="Symbol"/></w:rPr></w:rPrDefault></w:docDefaults>
	<w:style w:type="paragraph" w:styleId="Back"><w:rPr><w:rFonts w:ascii="Arial" w:hAnsi="Arial"/></w:rPr></w:style>`

func TestDOCXSymbolFontOfStyles(t *testing.T) {
	r, p, styled := docxScriptText, docxScriptParagraph, docxStyledParagraph
	char := func(style, more, text string) string {
		return docxFormatted(`<w:rStyle w:val="`+style+`"/>`+more, text)
	}
	const (
		arial   = `<w:rFonts w:ascii="Arial" w:hAnsi="Arial"/>`
		symbol  = `<w:rFonts w:ascii="Symbol" w:hAnsi="Symbol"/>`
		theme   = `<w:rFonts w:asciiTheme="minorHAnsi" w:hAnsiTheme="minorHAnsi"/>`
		letters = "m\uF06D"
	)
	for _, tc := range []struct{ name, styles, body, want string }{
		{"paragraph style", docxFontStyles, styled("Greek", r(letters)), "μμ"},
		{"base of the paragraph style", docxFontStyles, styled("GreekChild", r(letters)), "μμ"},
		{"style that changes the font back", docxFontStyles, styled("GreekBack", r(letters)), letters},
		{"style that changes the font back to a theme", docxFontStyles, styled("GreekTheme", r(letters)), letters},
		{"style that changes one font back", docxFontStyles, styled("GreekHalf", r(letters)), "mμ"},
		{"character style that changes the font back", docxFontStyles, styled("Greek", char("Letter", "", letters)), letters},
		{"run that changes the font back", docxFontStyles, styled("Greek", docxFormatted(arial, letters), docxFormatted(theme, letters)), letters + letters},
		{"character style", docxFontStyles, p(r("5 m"), char("Sign", "", letters), char("SignChild", "", letters), r("m")), "5 mμμμμm"},
		{"run after its character style", docxFontStyles, p(char("Sign", arial, letters), char("Letter", symbol, letters)), letters + "μμ"},
		{"run over the theme font of the defaults", `<w:docDefaults><w:rPrDefault><w:rPr>` + theme + `</w:rPr></w:rPrDefault></w:docDefaults>`, p(r("m"), docxFormatted(symbol, letters)), "mμμ"},
		{"direction of the paragraph style", docxFontStyles, styled("RightToLeft", docxFormatted(symbol, letters), docxFormatted(symbol+`<w:rtl w:val="0"/>`, letters)), letters + "μμ"},
		{"hint of the paragraph style", docxFontStyles, styled("EastAsian", docxFormatted(symbol, letters)), "μ\uF06D"},
		{"styles based on each other", docxFontStyles, styled("LoopB", r(letters)), "μ\uF06D"},
		{"font of a style before a tracked change", docxFontStyles, p(char("OldSign", "", letters)), letters},
		{"unknown styles", docxFontStyles, styled("Missing", char("Missing", "", letters)), letters},
		{"style of the other type", docxFontStyles, styled("Sign", char("Greek", "", letters)), letters},
		{"document defaults", docxFontDefaults, p(r(letters), docxFormatted(arial, letters)) + styled("Back", r(letters)), "μμ" + letters + "\n\n" + letters},
		{"document defaults and an unknown paragraph style", docxFontDefaults, styled("Missing", r(letters)), letters},
		{"document defaults in a table", docxFontDefaults, docxTableXML(docxRowXML(docxCellXML(p(r(letters), docxFormatted(symbol, letters))))), letters + "μμ"},
		{"default paragraph style", strings.Replace(docxFontStyles, `w:styleId="Normal"/>`, `w:styleId="Normal"><w:rPr>`+symbol+`</w:rPr></w:style>`, 1), p(r(letters)) + styled("EastAsian", r(letters)), "μμ\n\n" + letters},
		{"default character style", docxFontStyles + `<w:style w:type="character" w:default="1" w:styleId="Plain"><w:rPr>` + arial + `</w:rPr></w:style>`, styled("Greek", r(letters), char("Sign", "", letters)), letters + "μμ"},
		{"text box", docxFontStyles, styled("Greek", r(letters), `<w:r><w:drawing><w:txbxContent>`+p(r(letters))+`</w:txbxContent></w:drawing></w:r>`), letters + "\n\nμμ"},
		{"styles that cannot be read", `<w:style>`, styled("Greek", r(letters), docxFormatted(symbol, letters)), letters + "μμ"},
	} {
		for _, ns := range []struct{ name, word, office, math string }{
			{"transitional", docxWordNamespace, testDOCXOfficeNS, wordprocessingml.Math},
			{"strict", docxStrictNamespace, testDOCXStrictNS, wordprocessingml.StrictMath},
		} {
			t.Run(ns.name+"/"+tc.name, func(t *testing.T) {
				body := p(docxFormatted(arial, docxScriptLead)) + tc.body
				got, err := extractStoryFixture(t, "body", map[string]string{
					"_rels/.rels":              docxtest.Relationships(docxtest.Relationship(ns.office, "officeDocument", "m", "docs/main.xml")),
					"docs/main.xml":            docxWithMath(ns.math, docxtest.Document(ns.word, ns.office, body)),
					"docs/_rels/main.xml.rels": docxtest.Relationships(docxtest.Relationship(ns.office, "styles", "s", "look.xml")),
					"docs/look.xml":            docxtest.Story(ns.word, "styles", tc.styles),
				})
				require.NoError(t, err)
				require.Equal(t, docxScriptLead+"\n\n"+tc.want, got)
			})
		}
	}
}

// docFonts sets the fonts of basic letters, East Asian text and other letters, by
// their index in docFontTable.
func docFonts(ascii, eastAsia, other byte) []byte {
	return []byte{0x4F, 0x4A, ascii, 0, 0x50, 0x4A, eastAsia, 0, 0x51, 0x4A, other, 0}
}

func docInFont(font byte, text string, more ...byte) docRun {
	return docRun{text: text, modifiers: append(docFonts(font, docFontTimes, font), more...)}
}

func docWideInFont(font byte, text string, more ...byte) docRun {
	return docWide(docInFont(font, text, more...))
}

func TestDOCTextInSymbolFont(t *testing.T) {
	r, in, wide := docText, docInFont, docWideInFont
	with := func(text string, modifiers ...byte) docRun {
		return docWide(docRun{text: text, modifiers: modifiers})
	}
	symbol := docFonts(docFontSymbol, docFontTimes, docFontSymbol)
	for _, row := range []docScriptRow{
		{"letter", []docRun{r("Give 5 "), in(docFontSymbol, "m"), r("g once a day.")}, "Give 5 μg once a day."},
		{"private character", []docRun{r("Give 5 "), wide(docFontSymbol, "\uF06D"), r("g once a day.")}, "Give 5 μg once a day."},
		{"other fonts", []docRun{r("Give 5 m"), wide(docFontTimes, "m\uF06D"), wide(docFontWebdings, "a\uF061"), wide(docFontMissing, "m")}, "Give 5 mm\uF06Da\uF061m"},
		{"whole phrase", []docRun{wide(docFontSymbol, "a = 5 \uF0B1 0.1 \uF0A3 b")}, "α = 5 ± 0.1 ≤ β"},
		{"pictures", []docRun{wide(docFontWingdings, "J \uF0FC")}, "☺ ✓"},
		{"signs that other programs store as themselves", []docRun{in(docFontSymbol, "2 × 3 ± 1, ¬ £")}, "2 × 3 ± 1, ¬ £"},
		{"characters without a sign", []docRun{r("a"), wide(docFontSymbol, "`\uF07F\uF001"), r("b")}, "a\uFFFD\uFFFD\uFFFDb"},
		{"characters that the font does not have", []docRun{wide(docFontSymbol, "μ ≤ € … 世 😀 \uE123")}, "μ ≤ € … 世 😀 \uE123"},
		{"spaces, soft and other hyphens", []docRun{in(docFontSymbol, "a\u00A0b\u00ADg\x1eg")}, "α\u00A0β\u00ADγ-γ"},
		{"line break and tab", []docRun{in(docFontSymbol, "a\x0bb\tg")}, "α\nβ γ"},

		{"font of the basic letters only", []docRun{with("m\uF06D", 0x4F, 0x4A, docFontSymbol, 0)}, "μ\uF06D"},
		{"font of the other letters only", []docRun{with("m\uF06D", 0x51, 0x4A, docFontSymbol, 0)}, "mμ"},
		{"font of other scripts only", []docRun{with("m\uF06D", 0x50, 0x4A, docFontSymbol, 0, 0x5E, 0x4A, docFontSymbol, 0)}, "m\uF06D"},
		{"last font counts", []docRun{with("m", append(docFonts(docFontSymbol, docFontTimes, docFontSymbol), docFonts(docFontTimes, docFontTimes, docFontTimes)...)...), with("m", append(docFonts(docFontTimes, docFontTimes, docFontTimes), symbol...)...)}, "mμ"},
		{"complex script", []docRun{wide(docFontSymbol, "m", 0x82, 0x08, 1), wide(docFontSymbol, "m", 0x82, 0x08, 1, 0x5E, 0x4A, docFontSymbol, 0), wide(docFontSymbol, "m", 0x82, 0x08, 0)}, "mμμ"},
		{"right to left", []docRun{wide(docFontSymbol, "m", 0x5A, 0x08, 1), wide(docFontSymbol, "m", 0x5A, 0x08, 0x81), wide(docFontSymbol, "m", 0x5A, 0x08, 0x80)}, "mmμ"},
		{"East Asian hint", []docRun{with("m\uF06D", append(docFonts(docFontSymbol, docFontWebdings, docFontSymbol), 0x6F, 0x28, 1)...), with("m\uF06D", append(docFonts(docFontTimes, docFontSymbol, docFontTimes), 0x6F, 0x28, 1)...)}, "μ\uF06Dmμ"},
		{"complex script hint", []docRun{wide(docFontSymbol, "m\uF06D", 0x6F, 0x28, 2)}, "μ\uF06D"},
		{"other hints", []docRun{wide(docFontSymbol, "m\uF06D", 0x6F, 0x28, 0), wide(docFontSymbol, "\uF06D", 0x6F, 0x28, 0xFF)}, "μμμ"},
		{"plain text after the font", []docRun{wide(docFontSymbol, "m", 0x33, 0x2A, 0), with("m", append([]byte{0x33, 0x2A, 0}, symbol...)...)}, "mμ"},
		{"font that depends on the style", []docRun{wide(docFontSymbol, "m", 0x47, 0xCA, 0), wide(docFontSymbol, "m", 0x31, 0xCA, 0)}, "mm"},

		{"inserted symbol", []docRun{in(docFontWingdings, "(", 0x09, 0x6A, docFontWingdings, 0, 0xFC, 0xF0), in(docFontSymbol, "(m)")}, "✓(μ)"},
		{"tracked deletion", []docRun{r("5 "), in(docFontSymbol, "m", docMarkDeleted(1)...), r("g")}, "5 g"},
		{"hidden", []docRun{r("5 "), in(docFontSymbol, "m", docHidden(1)...), r("g")}, "5 g"},
		{"field", []docRun{in(docFontSymbol, "\x13REF m\x14m\x15"), r("g")}, "μg"},
		{"content control", []docRun{in(docFontWingdings, "<", 0x55, 0x08, 1), in(docFontWingdings, "J"), in(docFontWingdings, ">", 0x55, 0x08, 1)}, "☺"},
		{"raised sign", []docRun{r("10"), in(docFontSymbol, "-3", docAlign(1)...)}, "10^−3"},
		{"table cells", []docRun{in(docFontSymbol, "a\x07b\x07\x07"), r("End")}, "α\tβ\t\tEnd"},
	} {
		t.Run(row.name, func(t *testing.T) {
			got, err := extractDOCWithFonts(t, docFontTable(t), append([]docRun{r("Lead paragraph.\r")}, row.runs...)...)
			require.NoError(t, err)
			require.Equal(t, "Lead paragraph.\n\n"+row.want, got)
		})
	}
}

// Entries of the style sheet in TestDOCSymbolFontOfStyles.
const (
	docFontStyleNormal = iota
	docFontStyleGreek
	docFontStyleGreekChild
	docFontStyleGreekBack
	docFontStyleRightToLeft
	docFontStyleHint
	docFontStyleSign
	docFontStyleSignChild
	docFontStyleLetter
	docFontStyleLoop
	docFontStyleOutside
)

func docFontStyles() []docStyleSource {
	symbol, times := docFonts(docFontSymbol, docFontTimes, docFontSymbol), docFonts(docFontTimes, docFontTimes, docFontTimes)
	return []docStyleSource{
		{kind: 1, base: docNoBase},
		{kind: 1, base: docFontStyleNormal, properties: symbol},
		{kind: 1, base: docFontStyleGreek, properties: []byte{0x35, 0x08, 1}},
		{kind: 1, base: docFontStyleGreek, properties: times},
		{kind: 1, base: docFontStyleNormal, properties: []byte{0x5A, 0x08, 1}},
		{kind: 1, base: docFontStyleNormal, properties: []byte{0x50, 0x4A, docFontWebdings, 0, 0x6F, 0x28, 1}},
		{kind: 2, base: docNoBase, properties: symbol},
		{kind: 2, base: docFontStyleSign, properties: []byte{0x5A, 0x08, 0x80}},
		{kind: 2, base: docNoBase, properties: times},
		{kind: 2, base: docFontStyleLoop, properties: symbol},
	}
}

// docSheetFonts sets the fonts of the document defaults in a style sheet.
func docSheetFonts(sheet []byte, ascii, eastAsia, other uint16) []byte {
	const fontsOffset = 2 + 12
	for i, font := range []uint16{ascii, eastAsia, other} {
		binary.LittleEndian.PutUint16(sheet[fontsOffset+2*i:], font)
	}
	return sheet
}

func TestDOCSymbolFontOfStyles(t *testing.T) {
	const letters = "m\uF06D"
	r := docWide(docText(letters))
	run := func(modifiers ...byte) docRun { return docWide(docRun{text: letters, modifiers: modifiers}) }
	para := func(style int, runs ...docRun) docStyled {
		return docStyled{style, append(runs, docWide(docText("\r")))}
	}
	symbol, times := docFonts(docFontSymbol, docFontTimes, docFontSymbol), docFonts(docFontTimes, docFontTimes, docFontTimes)
	symbolDefaults := func(more ...docStyleSource) []byte {
		return docSheetFonts(docStyleSheet(t, 18, append(docFontStyles(), more...)...), docFontSymbol, docFontTimes, docFontSymbol)
	}
	normal := docStyleSheet(t, 18, docFontStyles()...)
	for _, tc := range []struct {
		name       string
		sheet      []byte
		paragraphs []docStyled
		want       string
	}{
		{"paragraph style", normal, []docStyled{para(docFontStyleGreek, r), para(0, r)}, "μμ\n\n" + letters},
		{"base of the paragraph style", normal, []docStyled{para(docFontStyleGreekChild, r)}, "μμ"},
		{"style that changes the font back", normal, []docStyled{para(docFontStyleGreekBack, r)}, letters},
		{"character style that changes the font back", normal, []docStyled{para(docFontStyleGreek, run(docCharStyle(docFontStyleLetter)...), r)}, letters + "μμ"},
		{"run that changes the font back", normal, []docStyled{para(docFontStyleGreek, run(times...), r)}, letters + "μμ"},
		{"character style", normal, []docStyled{para(0, r, run(docCharStyle(docFontStyleSign)...), run(docCharStyle(docFontStyleSignChild)...), r)}, letters + "μμμμ" + letters},
		{"character style resets the run", normal, []docStyled{para(0, run(append(docFonts(docFontSymbol, 0, docFontSymbol), docCharStyle(docFontStyleLetter)...)...), run(append(docFonts(docFontSymbol, 0, docFontSymbol), docCharStyle(docFontStyleOutside)...)...))}, letters + letters},
		{"character style keeps the direction", normal, []docStyled{para(0, run(append([]byte{0x5A, 0x08, 1}, docCharStyle(docFontStyleSign)...)...))}, letters},
		{"run after its character style", normal, []docStyled{para(0, run(docCharStyle(docFontStyleSign, times...)...), run(docCharStyle(docFontStyleLetter, symbol...)...))}, letters + "μμ"},
		{"plain text", normal, []docStyled{para(docFontStyleGreek, run(append(docCharStyle(docFontStyleLetter), 0x33, 0x2A, 0)...))}, "μμ"},
		{"direction of the paragraph style", normal, []docStyled{para(docFontStyleRightToLeft, run(symbol...), run(append([]byte{0x5A, 0x08, 0}, symbol...)...), run(append([]byte{0x5A, 0x08, 0x81}, symbol...)...))}, letters + "μμμμ"},
		{"hint of the paragraph style", normal, []docStyled{para(docFontStyleHint, run(0x4F, 0x4A, docFontSymbol, 0, 0x51, 0x4A, docFontSymbol, 0))}, "μ\uF06D"},
		{"style based on itself", normal, []docStyled{para(0, run(docCharStyle(docFontStyleLoop)...))}, "μμ"},
		{"unknown styles and those of the other type", normal, []docStyled{para(docFontStyleOutside, run(docCharStyle(docFontStyleOutside)...)), para(docFontStyleSign, run(docCharStyle(docFontStyleGreek)...))}, letters + "\n\n" + letters},
		{"document defaults", symbolDefaults(), []docStyled{para(0, r, run(times...)), para(-1, r), para(docFontStyleGreekBack, r)}, "μμ" + letters + "\n\nμμ\n\n" + letters},
		{"document defaults and an unknown paragraph style", symbolDefaults(), []docStyled{para(docFontStyleOutside, r)}, letters},
		{"document defaults and a table style without fonts", symbolDefaults(docStyleSource{kind: 3, base: docNoBase, properties: []byte{0x35, 0x08, 1}}), []docStyled{para(0, r)}, "μμ"},
		{"document defaults and a table style with fonts", symbolDefaults(docStyleSource{kind: 3, base: docNoBase, properties: times}), []docStyled{para(0, r, run(symbol...)), para(docFontStyleGreek, r)}, letters + "μμ\n\nμμ"},
	} {
		for _, perPage := range []int{1, 29} {
			t.Run(tc.name, func(t *testing.T) {
				lead := docStyled{docFontStyleGreekBack, []docRun{{text: "Lead paragraph.\r", modifiers: times}}}
				word, table := docStyledStreams(t, tc.sheet, perPage, append([]docStyled{lead}, tc.paragraphs...)...)
				got, err := extractDOCStreams(t, word, appendDOCFixtureTable(t, word, table, 15, docFontTable(t)))
				require.NoError(t, err)
				require.Equal(t, "Lead paragraph.\n\n"+tc.want, got)
			})
		}
	}
}

// Without a font table or with a damaged style sheet or list of paragraphs, a
// letter is never replaced on a guess.
func TestDOCSymbolFontWithoutProperties(t *testing.T) {
	const letters = "m\uF06D"
	symbol := docFonts(docFontSymbol, docFontTimes, docFontSymbol)
	sheet := docSheetFonts(docStyleSheet(t, 18, docFontStyles()...), docFontSymbol, docFontTimes, docFontSymbol)
	extract := func(fonts []byte, change func(word []byte)) string {
		word, table := docStyledStreams(t, sheet, 29, docStyled{docFontStyleNormal, []docRun{docWide(docText("Lead paragraph. " + letters)), docWide(docRun{text: letters + "\r", modifiers: symbol})}})
		table = appendDOCFixtureTable(t, word, table, 15, fonts)
		change(word)
		got, err := extractDOCStreams(t, word, table)
		require.NoError(t, err)
		return strings.TrimPrefix(got, "Lead paragraph. ")
	}
	size := func(index int) func([]byte) {
		return func(word []byte) { binary.LittleEndian.PutUint32(word[0x9A+8*index+4:], 11) }
	}
	require.Equal(t, letters+letters, extract(nil, func([]byte) {}), "no font table")
	require.Equal(t, letters+"μμ", extract(docFontTable(t), size(1)), "cut style sheet")
	require.Equal(t, letters+"μμ", extract(docFontTable(t), size(13)), "cut list of paragraphs")
}

// A fast save stores changed properties with a piece of text. They are not read and can
// set the font back, so a letter of such a piece stays as stored.
func TestDOCSymbolFontOfPieceWithProperties(t *testing.T) {
	symbol := docFonts(docFontSymbol, docFontTimes, docFontSymbol)
	for properties, want := range map[uint16]string{0: "Give 5 μg or 5 μg.", 1: "Give 5 mg or 5 μg."} {
		word, table := docRunStreams(t, docText("Give 5 "), docNewPiece(docRun{text: "m", modifiers: symbol}), docNewPiece(docText("g or 5 ")), docRun{text: "m", modifiers: symbol}, docText("g."))
		const pieces, second = 3, 1
		binary.LittleEndian.PutUint16(table[5+4*(pieces+1)+8*second+6:], properties)
		got, err := extractDOCStreams(t, word, appendDOCFixtureTable(t, word, table, 15, docFontTable(t)))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

// A long text stops at the limit and is not copied as a whole first.
func TestSymbolFontTextStopsAtLimit(t *testing.T) {
	shown, err := wordSymbolFonts{ascii: wordFontSymbol}.shown([]byte("mm"), domain.MaxContentBytes-3)
	require.ErrorIs(t, err, ErrContentTooLarge)
	require.Empty(t, shown)
}

// The signs count toward the text limit with their own size.
func TestSymbolFontTextSharesTextLimit(t *testing.T) {
	const signs = domain.MaxContentBytes / 2
	for _, extra := range []string{"", "m"} {
		text := strings.Repeat("m", signs) + extra
		got, err := extractDOCXBody(t, docxScriptParagraph(docxInFont("Symbol", text)))
		fromDOC, docErr := extractDOCWithFonts(t, docFontTable(t), docInFont(docFontSymbol, text))
		if extra != "" {
			require.ErrorIs(t, err, ErrContentTooLarge)
			require.ErrorIs(t, docErr, ErrContentTooLarge)
			continue
		}
		require.NoError(t, err)
		require.NoError(t, docErr)
		require.Equal(t, strings.Repeat("μ", signs), got)
		require.Equal(t, got, fromDOC)
	}
}
