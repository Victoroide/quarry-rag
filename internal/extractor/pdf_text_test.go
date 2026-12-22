package extractor

import (
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf16"

	"github.com/Victoroide/quarry-rag/internal/pdf"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// pdfTextCase is one page of text. Forms are painted as X1, X2 and so on.
type pdfTextCase struct {
	name, content, want string
	forms               []pdfTextForm
}

type pdfTextForm struct{ matrix, content string }

// pdfHuge is a finite real whose products overflow.
var pdfHuge = "1" + strings.Repeat("0", 300) + ".0"

// pdfTextFontMap maps the codes of F4 to the Unicode values they equal.
const pdfTextFontMap = "/CIDInit /ProcSet findresource begin 12 dict begin begincmap " +
	"1 begincodespacerange <0000> <FFFF> endcodespacerange " +
	"4 beginbfrange <0020> <007E> <0020> <3040> <30FF> <3040> <4E00> <9FFF> <4E00> <AC00> <D7AF> <AC00> endbfrange " +
	"endcmap CMapName currentdict /CMap defineresource pop end end"

// pdfTextPage returns one page whose resources name F1 (Helvetica without
// widths), F2 (Helvetica-Bold without widths), F3 (a simple font of unknown
// widths), F4 (a composite font whose codes equal their Unicode values), F5 (a
// Type3 font with a zero matrix), F6 (a font with huge widths), F7 (a
// composite font of half-em glyphs without a Unicode map) and F8 (a UniGB-UCS2-H
// font whose ASCII glyphs are half an em wide).
func pdfTextPage(content string, forms ...pdfTextForm) []byte {
	hugeWidths := strings.TrimSpace(strings.Repeat(pdfHuge+" ", 95))
	objects := [][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		nil,
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>"),
		[]byte("<< /Type /Font /Subtype /TrueType /BaseFont /Unlisted /Encoding /WinAnsiEncoding >>"),
		[]byte("<< /Type /Font /Subtype /Type0 /BaseFont /Unicode /Encoding /Identity-H /DescendantFonts [9 0 R] /ToUnicode 10 0 R >>"),
		[]byte("<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Unicode /DW 1000 /W [32 [278] 33 126 500] " +
			"/CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> >>"),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(pdfTextFontMap), pdfTextFontMap),
		[]byte("<< /Type /Font /Subtype /Type3 /FontMatrix [0 0 0 0 0 0] /FontBBox [0 0 0 0] /CharProcs << >> /Resources << >> " +
			"/FirstChar 32 /LastChar 32 /Widths [500] /Encoding /WinAnsiEncoding >>"),
		fmt.Appendf(nil, "<< /Type /Font /Subtype /TrueType /BaseFont /Huge /FirstChar 32 /LastChar 126 /Widths [%s] /Encoding /WinAnsiEncoding >>", hugeWidths),
		[]byte("<< /Type /Font /Subtype /Type0 /BaseFont /Symbols /Encoding /Identity-H /DescendantFonts [<< /Type /Font /Subtype /CIDFontType2 " +
			"/BaseFont /Symbols /DW 500 /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> >>] >>"),
		[]byte("<< /Type /Font /Subtype /Type0 /BaseFont /STSong-Light /Encoding /UniGB-UCS2-H /DescendantFonts [<< /Type /Font /Subtype /CIDFontType0 " +
			"/BaseFont /STSong-Light /DW 1000 /W [1 95 500] /CIDSystemInfo << /Registry (Adobe) /Ordering (GB1) /Supplement 2 >> >>] /ToUnicode 10 0 R >>"),
	}
	var xobjects strings.Builder
	for i, form := range forms {
		objects = append(objects, pdfForm(form.matrix, form.content))
		fmt.Fprintf(&xobjects, "/X%d %d 0 R ", i+1, len(objects))
	}
	objects[2] = fmt.Appendf(nil, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << "+
		"/Font << /F1 5 0 R /F2 6 0 R /F3 7 0 R /F4 8 0 R /F5 11 0 R /F6 12 0 R /F7 13 0 R /F8 14 0 R >> /XObject << %s>> >> >>", xobjects.String())
	return testutil.PDFWithObjects(objects)
}

// checkPDFTextCases requires the expected text on both paths. A case without
// expected text only needs both paths to agree without an error.
func checkPDFTextCases(t *testing.T, cases []pdfTextCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, pdfTextPage(tc.content, tc.forms...))
			require.Empty(t, got.Error)
			require.Empty(t, got.PagesError)
			if tc.want != "" {
				require.Equal(t, tc.want, got.Text)
			}
			require.Equal(t, got.Text, got.PagesText)
		})
	}
}

var pdfPositioningCases = []pdfTextCase{
	{name: "line moved by Td", content: "BT /F1 12 Tf 72 720 Td (The service restarts the) Tj 0 -14 Td (worker after a failure.) Tj ET",
		want: "The service restarts the\nworker after a failure."},
	{name: "line moved by Tm", content: "BT /F1 12 Tf 1 0 0 1 72 720 Tm (The service restarts the) Tj 1 0 0 1 72 706 Tm (worker after a failure.) Tj ET",
		want: "The service restarts the\nworker after a failure."},
	{name: "word gaps in a text array", content: "BT /F1 12 Tf 72 720 Td [(The)-333(service)-333(restarts)-334(the)-333(worker.)]TJ ET",
		want: "The service restarts the worker."},
	{name: "gap moved by Td", content: "BT /F1 12 Tf 72 720 Td (Total) Tj 200 0 Td (1,250) Tj ET",
		want: "Total 1,250"},
	{name: "TD and T*", content: "BT /F1 12 Tf 72 720 Td (First line of text) Tj 0 -14 TD (Second line of text) Tj T* (Third line of text) Tj ET",
		want: "First line of text\nSecond line of text\nThird line of text"},
	{name: "quote operators set the spacing", content: `BT /F1 12 Tf 14 TL 72 720 Td (First line) Tj (Second line) ' 2 1 (Third line) " (.) Tj ET`,
		want: "First line\nSecond line\nThird line."},
	{name: "scaled Tm", content: "BT /F1 1 Tf 12 0 0 12 72 720 Tm [(Scaled)-333(words)]TJ 0 -1.2 Td (next line) Tj ET",
		want: "Scaled words\nnext line"},
	{name: "horizontal scaling", content: "BT /F1 12 Tf 50 Tz 72 720 Td (Narrow) Tj 23 0 Td (text) Tj ET",
		want: "Narrow text"},
	{name: "word spacing is part of the advance", content: "BT /F1 12 Tf 6 Tw 72 720 Td (Total due) Tj (:) Tj ET",
		want: "Total due:"},
	{name: "character spacing is part of the advance", content: "BT /F1 12 Tf 2 Tc 72 720 Td (Total amount) Tj (:) Tj ET",
		want: "Total amount:"},
	{name: "rotated page", content: "q 0 1 -1 0 612 0 cm BT /F1 12 Tf 72 300 Td (Rotated first line) Tj 0 -14 Td (second line) Tj ET Q",
		want: "Rotated first line\nsecond line"},
	{name: "form with a matrix", content: "BT /F1 12 Tf 72 720 Td (Re) Tj ET /X1 Do",
		forms: []pdfTextForm{{"/Matrix [2 0 0 2 87.34 0]", "BT /F1 6 Tf 0 360 Td (start the worker) Tj ET"}},
		want:  "Restart the worker"},
	{name: "dot leaders", content: "BT /F1 12 Tf 72 720 Td [(Graphviz)-250(as)-250(a)-250(library)-500(.)-500(.)-500(.)-500(.)-500(.)-500(9)]TJ ET",
		want: "Graphviz as a library . . . . . 9"},
	{name: "UniGB-UCS2-H words moved by Td", content: "BT /F1 12 Tf 72 740 Td (Word gaps) Tj ET BT /F8 12 Tf 72 720 Td <0061006E> Tj 15 0 Td <0061006E0064> Tj ET",
		want: "Word gaps\nan and"},
	{name: "UniGB-UCS2-H words in two text objects", content: "BT /F1 12 Tf 72 740 Td (Word gaps) Tj ET BT /F8 12 Tf 72 720 Td <0061> Tj ET " +
		"BT /F8 12 Tf 81 720 Td <0077006F0072006B> Tj ET",
		want: "Word gaps\na work"},
}

func TestPDFTextPositioning(t *testing.T) {
	checkPDFTextCases(t, pdfPositioningCases)
}

var pdfWholeWordCases = []pdfTextCase{
	{name: "kerning", content: "BT /F1 12 Tf 72 720 Td [(A)-27(V)80(A)74(T)-18(AR W)40(a)-30(ve)]TJ ET",
		want: "AVATAR Wave"},
	{name: "heading spaced by a text array", content: "BT /F1 12 Tf 72 720 Td [(A)-300(N)-300(N)-300(U)-300(A)-300(L)-300(R)-300(E)-300(P)-300(O)-300(R)-300(T)]TJ ET",
		want: "ANNUALREPORT"},
	{name: "word gap of a heading spaced by a text array", content: "BT /F1 12 Tf 72 720 Td " +
		"[(A)-300(N)-300(N)-300(U)-300(A)-300(L)-900(R)-300(E)-300(P)-300(O)-300(R)-300(T)]TJ ET",
		want: "ANNUAL REPORT"},
	{name: "heading spaced by Tc", content: "BT /F1 12 Tf 4 Tc 72 720 Td (A) Tj (N) Tj (N) Tj (U) Tj (A) Tj (L) Tj " +
		"80.67 0 Td (R) Tj (E) Tj (P) Tj (O) Tj (R) Tj (T) Tj ET",
		want: "ANNUAL REPORT"},
	{name: "one Td per glyph", content: "BT /F1 12 Tf 72 720 Td (R) Tj 8.664 0 Td (e) Tj 6.672 0 Td (p) Tj 6.672 0 Td (o) Tj " +
		"6.672 0 Td (r) Tj 3.996 0 Td (t) Tj 6.672 0 Td (c) Tj 6 0 Td (a) Tj 6.672 0 Td (r) Tj 3.996 0 Td (d) Tj ET",
		want: "Report card"},
	{name: "font change inside a word", content: "BT /F1 12 Tf 72 720 Td (Bold) Tj /F2 12 Tf (faced type) Tj ET",
		want: "Boldfaced type"},
	{name: "word across two text objects", content: "BT /F1 12 Tf 72 720 Td (Re) Tj ET BT /F1 12 Tf 87.34 720 Td (start the worker) Tj ET",
		want: "Restart the worker"},
	{name: "words in two text objects", content: "BT /F1 12 Tf 72 720 Td (Total) Tj ET BT /F1 12 Tf 101.5 720 Td (cost) Tj ET",
		want: "Total cost"},
	{name: "columns in two text objects", content: "BT /F1 12 Tf 72 720 Td (Total) Tj ET BT /F1 12 Tf 301.5 720 Td (cost) Tj ET",
		want: "Total\ncost"},
	{name: "superscript", content: "BT /F1 12 Tf 72 720 Td (Area 25 m) Tj /F1 7 Tf 55.4 4 Td (2) Tj /F1 12 Tf 3.9 -4 Td ( in total) Tj ET",
		want: "Area 25 m2 in total"},
	{name: "subscript", content: "BT /F1 12 Tf 72 720 Td (H) Tj /F1 7 Tf 8.66 -2 Td (2) Tj /F1 12 Tf 3.9 2 Td (O boils at sea level) Tj ET",
		want: "H2O boils at sea level"},
	{name: "raised note mark after a year in its own text object", content: "BT /F1 12 Tf 72 720 Td (Founded in 1998) Tj ET " +
		"BT /F1 7 Tf 162.5 724 Td (1) Tj ET BT /F1 12 Tf 166.4 720 Td (, the firm grew.) Tj ET",
		want: "Founded in 1998 1, the firm grew."},
	{name: "raised note mark after a year moved by Td", content: "BT /F1 12 Tf 72 720 Td (Founded in 1998) Tj /F1 7 Tf 90.5 4 Td (1) Tj " +
		"/F1 12 Tf 3.9 -4 Td (, the firm grew.) Tj ET",
		want: "Founded in 1998 1, the firm grew."},
	{name: "ion charge after a subscript set by text rise", content: "BT /F1 12 Tf 72 700 Td (the NH) Tj /F1 8 Tf -2.4 Ts (4) Tj 4.8 Ts (+) Tj /F1 12 Tf 0 Ts ( ion) Tj ET", want: "the NH4+ ion"},
	{name: "note mark raised over half the line by text rise", content: "BT /F1 12 Tf 72 700 Td (word) Tj /F1 7 Tf 6.6 Ts (12) Tj /F1 12 Tf 0 Ts ( next) Tj ET", want: "word12 next"},
	{name: "raised note mark after a year by text rise", content: "BT /F1 12 Tf 72 720 Td (Founded in 1998) Tj /F1 7 Tf 4 Ts (1) Tj " +
		"/F1 12 Tf 0 Ts (, the firm grew.) Tj ET",
		want: "Founded in 1998 1, the firm grew."},
	{name: "lowered digit after a number in its own text object", content: "BT /F1 12 Tf 72 720 Td (Value 1010) Tj ET BT /F1 7 Tf 133.1 718 Td (2) Tj ET",
		want: "Value 1010 2"},
	{name: "raised signed exponent in its own text object", content: "BT /F1 12 Tf 72 720 Td (1.6 x 10) Tj ET BT /F1 7 Tf 115 725 Td (-19) Tj ET",
		want: "1.6 x 10 -19"},
	{name: "number range on one baseline", content: "BT /F1 12 Tf 72 720 Td (pages 10) Tj ET BT /F1 12 Tf 121.4 720 Td (-19) Tj ET",
		want: "pages 10-19"},
	{name: "number spaced by a text array", content: "BT /F1 12 Tf 72 740 Td (Year of issue) Tj ET BT /F1 12 Tf 72 720 Td [(2)-300(0)-300(2)-300(4)] TJ ET",
		want: "Year of issue\n2024"},
	{name: "number with one Td per digit", content: "BT /F1 12 Tf 72 740 Td (Year of issue) Tj ET " +
		"BT /F1 12 Tf 72 720 Td (2) Tj 9.072 0 Td (0) Tj 9.072 0 Td (2) Tj 9.072 0 Td (4) Tj ET",
		want: "Year of issue\n2024"},
	{name: "code spaced by a text array", content: "BT /F1 12 Tf 72 740 Td (Member) Tj ET " +
		"BT /F1 12 Tf 72 720 Td [(I)-300(D)-300(-)-300(4)-300(2)-300(1)-300(7)] TJ ET",
		want: "Member\nID-4217"},
	{name: "existing space", content: "BT /F1 12 Tf 72 720 Td [(The )-300( service)]TJ ET",
		want: "The  service"},
	{name: "word after glyphs that cannot be decoded", content: "BT /F1 12 Tf 72 720 Td (Vowels:) Tj /F7 12 Tf 50 0 Td <00070034> Tj " +
		"/F1 12 Tf ( h) Tj 22.672 0 Td (ow and more) Tj ET",
		want: "Vowels: how and more"},
	{name: "line of glyphs that cannot be decoded", content: "BT /F1 12 Tf 72 720 Td (First line) Tj /F7 12 Tf 0 -14 Td <00070034> Tj " +
		"/F1 12 Tf 0 -14 Td (Third line) Tj ET",
		want: "First line\nThird line"},
	{name: "line that starts with glyphs that cannot be decoded", content: "BT /F1 12 Tf 72 720 Td (First line) Tj /F7 12 Tf 0 -14 Td <0007> Tj " +
		"/F1 12 Tf (second line) Tj ET",
		want: "First line\nsecond line"},
}

func TestPDFTextKeepsWordsWhole(t *testing.T) {
	checkPDFTextCases(t, pdfWholeWordCases)
}

var pdfScriptCases = []pdfTextCase{
	{name: "justified Chinese", content: "BT /F4 12 Tf 72 720 Td [<4E2D6587>-300<65876863>-300<51855BB9>]TJ ET",
		want: "中文文档内容"},
	{name: "Chinese placed by Td", content: "BT /F4 12 Tf 72 720 Td <4E2D6587> Tj 26 0 Td <65876863> Tj ET",
		want: "中文文档"},
	{name: "justified Japanese", content: "BT /F4 12 Tf 72 720 Td [<65E5672C8A9E306E>-300<658766F830673059>]TJ ET",
		want: "日本語の文書です"},
	{name: "Korean word gap", content: "BT /F4 12 Tf 72 720 Td [<D55CAD6DC5B4>-300<BB38C11C>]TJ ET",
		want: "한국어 문서"},
	{name: "Korean word across two text objects", content: "BT /F4 12 Tf 72 720 Td <D55CAD6D> Tj ET BT /F4 12 Tf 96 720 Td [<C5B4>-300<BB38C11C>] TJ ET",
		want: "한국어 문서"},
}

func TestPDFTextScripts(t *testing.T) {
	checkPDFTextCases(t, pdfScriptCases)
}

var pdfUnknownWidthCases = []pdfTextCase{
	{name: "gaps in a text array", content: "BT /F3 12 Tf 72 720 Td [(The)-333(service)]TJ ET",
		want: "The service"},
	{name: "small gap moved by Td", content: "BT /F3 12 Tf 72 720 Td (Re) Tj 15.336 0 Td (start the worker) Tj ET",
		want: "Restart the worker"},
	{name: "wide gap moved by Td", content: "BT /F3 12 Tf 72 720 Td (Total) Tj 200 0 Td (1,250) Tj ET",
		want: "Total 1,250"},
	{name: "new text object", content: "BT /F3 12 Tf 72 720 Td (Re) Tj ET BT /F3 12 Tf 87.34 720 Td (start the worker) Tj ET",
		want: "Re\nstart the worker"},
	{name: "new line moved by Td", content: "BT /F3 12 Tf 72 720 Td (first line) Tj 0 -14 Td (second line) Tj ET",
		want: "first line\nsecond line"},
}

func TestPDFTextUnknownWidths(t *testing.T) {
	checkPDFTextCases(t, pdfUnknownWidthCases)
}

var pdfExtremeNumberCases = []pdfTextCase{
	{name: "zero font size", content: "BT /F1 0 Tf 72 720 Td (Zero font) Tj (size text) Tj ET"},
	{name: "negative font size", content: "BT /F1 -12 Tf 72 720 Td [(Negative)-333(size)] TJ 0 -14 Td (next) Tj ET"},
	{name: "huge font size", content: "BT /F1 " + pdfHuge + " Tf 72 720 Td (Huge font) Tj (size text) Tj ET"},
	{name: "zero matrix", content: "0 0 0 0 0 0 cm BT /F1 12 Tf 72 720 Td (Zero) Tj (matrix) Tj ET"},
	{name: "infinite matrix", content: strings.Repeat(pdfHuge+" 0 0 "+pdfHuge+" 0 0 cm ", 2) + "BT /F1 12 Tf 72 720 Td (Infinite) Tj (matrix) Tj ET"},
	{name: "undefined matrix", content: strings.Repeat(pdfHuge+" 0 0 "+pdfHuge+" 0 0 cm ", 2) + "0 0 0 0 0 0 cm BT /F1 12 Tf (Undefined) Tj (matrix) Tj ET"},
	{name: "mirrored matrix", content: "-1 0 0 -1 612 792 cm BT /F1 12 Tf 72 72 Td [(Mirrored)-333(page)] TJ 0 -14 Td (next) Tj ET"},
	{name: "zero text matrix", content: "BT /F1 12 Tf 0 0 0 0 0 0 Tm (Zero) Tj (text matrix) Tj ET"},
	{name: "huge text matrix", content: "BT /F1 12 Tf " + pdfHuge + " 0 0 " + pdfHuge + " 0 0 Tm (Huge) Tj (text matrix) Tj ET"},
	{name: "huge moves", content: "BT /F1 12 Tf " + pdfHuge + " " + pdfHuge + " Td (Far) Tj -" + pdfHuge + " 0 Td (away) Tj 1 1 Td (back) Tj ET"},
	{name: "huge text array number", content: "BT /F1 12 Tf 72 720 Td [(Huge)-" + pdfHuge + "(gap)" + pdfHuge + "(back)] TJ ET"},
	{name: "zero, negative and huge scaling", content: "BT /F1 12 Tf 0 Tz 72 720 Td (Zero) Tj (scale) Tj -100 Tz (Negative) Tj (scale) Tj " +
		pdfHuge + " Tz (Huge) Tj (scale) Tj ET"},
	{name: "huge spacing", content: "BT /F1 12 Tf " + pdfHuge + " Tc " + pdfHuge + " Tw 72 720 Td (Huge spacing) Tj (here) Tj ET"},
	{name: "huge leading", content: "BT /F1 12 Tf " + pdfHuge + " TL 72 720 Td (Huge) Tj T* (leading) Tj (quote) ' " +
		pdfHuge + " -" + pdfHuge + " (double) \" ET"},
	{name: "missing operands", content: "BT /F1 12 Tf Td (Missing) Tj 1 Tm (operands) Tj Tc Tw Tz TL Ts (are) Tj TD T* (ignored) Tj ET"},
	{name: "zero, negative and huge rise", content: "BT /F1 12 Tf 72 720 Td 0 Ts (Zero) Tj (rise) Tj -4 Ts (Negative) Tj (rise) Tj " +
		pdfHuge + " Ts (Huge) Tj (rise) Tj -" + pdfHuge + " Ts (back) Tj 0 Ts (down) Tj ET"},
	{name: "zero font matrix", content: "BT /F5 12 Tf 72 720 Td (Zero) Tj (font matrix) Tj ET"},
	{name: "huge widths", content: "BT /F6 12 Tf 72 720 Td (Huge) Tj (widths) Tj 0 -14 Td [(next)-333(line)] TJ ET"},
	{name: "zero form matrix", content: "BT /F1 12 Tf 72 720 Td (Before) Tj ET /X1 Do",
		forms: []pdfTextForm{{"/Matrix [0 0 0 0 0 0]", "BT /F1 12 Tf 72 700 Td (Zero) Tj (form) Tj ET"}}},
	{name: "huge form matrix", content: "/X1 Do BT /F1 12 Tf 72 720 Td (After) Tj ET",
		forms: []pdfTextForm{{"/Matrix [" + pdfHuge + " 0 0 " + pdfHuge + " 0 0]", "BT /F1 12 Tf 72 700 Td (Huge) Tj (form) Tj ET"}}},
}

func TestPDFTextExtremeNumbers(t *testing.T) {
	checkPDFTextCases(t, pdfExtremeNumberCases)
}

// TestPDFTextKeepsCharacters requires that positions add only white space: the
// text of each page above without white space equals its shown strings in
// drawing order.
func TestPDFTextKeepsCharacters(t *testing.T) {
	for _, cases := range [][]pdfTextCase{pdfPositioningCases, pdfWholeWordCases, pdfScriptCases, pdfUnknownWidthCases, pdfExtremeNumberCases} {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := extractPDFBothPaths(t, pdfTextPage(tc.content, tc.forms...))
				shown := pdfShownStrings(t, tc.content, tc.forms)
				require.NotEmpty(t, shown)
				require.Equal(t, shown, withoutSpace(got.Text))
				require.Equal(t, shown, withoutSpace(got.PagesText))
			})
		}
	}
}

func withoutSpace(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

// pdfShownStrings reads the strings of the show operators in drawing order,
// entering forms where they are painted. Codes of F4 and F8 are UTF-16 values,
// F7 shows no text and all other codes are ASCII.
func pdfShownStrings(t *testing.T, content string, forms []pdfTextForm) string {
	t.Helper()
	var text strings.Builder
	var read func(content string, depth int)
	read = func(content string, depth int) {
		require.Less(t, depth, 4)
		stream := &pdfContent{}
		stream.file.WriteString(pdfContentHead + content + "\n")
		value, err := stream.stream()
		require.NoError(t, err)
		font := ""
		show := func(v pdf.Value) {
			if v.Kind() != pdf.String {
				return
			}
			raw := v.RawString()
			if font == "F7" {
				return
			}
			if font != "F4" && font != "F8" {
				text.WriteString(raw)
				return
			}
			codes := make([]uint16, 0, len(raw)/2)
			for i := 0; i+1 < len(raw); i += 2 {
				codes = append(codes, uint16(raw[i])<<8|uint16(raw[i+1]))
			}
			text.WriteString(string(utf16.Decode(codes)))
		}
		pdf.Interpret(value, func(stack *pdf.Stack, op string) {
			args := make([]pdf.Value, stack.Len())
			for i := len(args) - 1; i >= 0; i-- {
				args[i] = stack.Pop()
			}
			switch {
			case op == "Tf" && len(args) == 2:
				font = args[0].Name()
			case (op == "Tj" || op == "'") && len(args) == 1, op == "\"" && len(args) == 3:
				show(args[len(args)-1])
			case op == "TJ" && len(args) == 1:
				for i := range args[0].Len() {
					show(args[0].Index(i))
				}
			case op == "Do" && len(args) == 1:
				var index int
				_, err := fmt.Sscanf(args[0].Name(), "X%d", &index)
				require.NoError(t, err)
				saved := font
				read(forms[index-1].content, depth+1)
				font = saved
			}
		})
	}
	read(content, 0)
	return withoutSpace(text.String())
}
