package extractor

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/ascii85"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pdf"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const (
	pdfQuarterlyForm = "BT /F1 12 Tf (Quarterly revenue grew by twelve percent) Tj ET"
	pdfSafetyNotice  = `BT /F1 12 Tf 14 TL (Safety notice for the operator) Tj 0 0 (Disconnect power before servicing) " ET`
	pdfBefore        = "BT /F1 12 Tf (Text before the content) Tj ET "
	pdfAfter         = " BT /F1 12 Tf (Text after the content) Tj ET"
)

// pdfForm returns a Form XObject with optional resources.
func pdfForm(resources, content string) []byte {
	return fmt.Appendf(nil, "<< /Type /XObject /Subtype /Form /BBox [0 0 612 792] %s /Length %d >>\nstream\n%s\nendstream", resources, len(content), content)
}

// pdfTextFixture builds pages that share the fonts F1 (WinAnsi), F2 (MacRoman)
// and F3 (a composite font without a Unicode map) and the extra resources.
// Extra objects are numbered from 6.
func pdfTextFixture(resources string, extras [][]byte, streams ...string) []byte {
	objects := [][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"), nil,
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /MacRomanEncoding >>"),
		[]byte("<< /Type /Font /Subtype /Type0 /BaseFont /Archive /Encoding /Identity-H >>"),
	}
	objects = append(objects, extras...)
	var kids strings.Builder
	for _, stream := range streams {
		page, contents := len(objects)+1, len(objects)+2
		fmt.Fprintf(&kids, "%d 0 R ", page)
		objects = append(objects,
			fmt.Appendf(nil, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources << /Font << /F1 3 0 R /F2 4 0 R /F3 5 0 R >> %s >> >>", contents, resources),
			fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	objects[1] = fmt.Appendf(nil, "<< /Type /Pages /Kids [%s] /Count %d >>", kids.String(), len(streams))
	return testutil.PDFWithObjects(objects)
}

func TestPDFDefaultTextMatchesPageAware(t *testing.T) {
	quarterly := [][]byte{pdfForm("", pdfQuarterlyForm)}
	for _, tc := range []struct {
		name, want string
		data       []byte
	}{
		{"form only", "Quarterly revenue grew by twelve percent",
			testutil.PDFWithPageResources([]string{"/Heading Do"}, "/Heading 5 0 R", quarterly)},
		{"quote operator", "Safety notice for the operator\nDisconnect power before servicing",
			testutil.PDFWithPageStreams(pdfSafetyNotice)},
		{"four pages", "Page one introduction text\n\nQuarterly revenue grew by twelve percent\n\n" +
			"Safety notice for the operator\nDisconnect power before servicing\n\nThe quick brown fox jumps",
			testutil.PDFWithPageResources([]string{
				"BT /F1 12 Tf (Page one introduction text) Tj ET", "/Heading Do", pdfSafetyNotice,
				"BT /F1 12 Tf (The quick brown fox jumps) Tj ET",
			}, "/Heading 5 0 R", quarterly)},
		{"form inside a form", "Nested form text survives",
			testutil.PDFWithPageResources([]string{"/Outer Do"}, "/Outer 5 0 R", [][]byte{
				pdfForm("/Resources << /Font << /F1 3 0 R >> /XObject << /Inner 6 0 R >> >>", "/Inner Do"),
				pdfForm("", "BT /F1 12 Tf (Nested form text survives) Tj ET"),
			})},
		{"form with its own font", "Caf\u00e9 menu",
			testutil.PDFWithPageResources([]string{"/Menu Do"}, "/Menu 5 0 R", [][]byte{
				pdfForm("/Resources << /Font << /F1 6 0 R >> >>", `BT /F1 12 Tf (Caf\216 menu) Tj ET`),
				[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /MacRomanEncoding >>"),
			})},
		{"single and double quote", "First line\nSecond line\nThird line",
			testutil.PDFWithPageStreams(`BT /F1 12 Tf 14 TL (First line) Tj (Second line) ' 2 1 (Third line) " ET`)},
		{"font chosen by a graphics state", "Caf\u00e9 menu",
			pdfTextFixture("/ExtGState << /GS1 << /Type /ExtGState /Font [4 0 R 12] >> >>", nil,
				`BT /F1 12 Tf ET q /GS1 gs BT (Caf\216 menu) Tj ET Q`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, tc.data)
			require.Equal(t, pdfResult{Text: tc.want, PagesText: tc.want}, got)
		})
	}
}

func TestPDFDefaultReadsFlatPageTree(t *testing.T) {
	for _, count := range []int{300, domain.MaxPDFPages} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			streams := make([]string, count)
			lines := make([]string, count)
			for i := range streams {
				lines[i] = fmt.Sprintf("Line on page %d", i+1)
				streams[i] = "BT /F1 12 Tf (" + lines[i] + ") Tj ET"
			}
			want := strings.Join(lines, "\n\n")
			got := extractPDFBothPaths(t, testutil.PDFWithPageStreams(streams...))
			require.Equal(t, pdfResult{Text: want, PagesText: want}, got)
		})
	}
}

func TestPDFDefaultKeepsPageTreeFallback(t *testing.T) {
	pages := func(count int) []byte {
		return testutil.PDFWithObjects([][]byte{
			[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
			fmt.Appendf(nil, "<< /Type /Pages /Kids [4 0 R 6 0 R] /Count %d >>", count),
			[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"),
			[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 3 0 R >> >> >>"),
			[]byte("<< /Length 37 >>\nstream\nBT /F1 12 Tf (First page text) Tj ET\nendstream"),
			[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 7 0 R /Resources << /Font << /F1 3 0 R >> >> >>"),
			[]byte("<< /Length 38 >>\nstream\nBT /F1 12 Tf (Second page text) Tj ET\nendstream"),
		})
	}
	for _, tc := range []struct {
		name       string
		count      int
		want, tree string
	}{
		{"count above the pages", 3, "First page text\n\nSecond page text", "page count does not match page tree"},
		{"count below the pages", 1, "First page text", "invalid or over-budget page count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, pages(tc.count))
			require.Empty(t, got.Error)
			require.Equal(t, tc.want, got.Text)
			require.Contains(t, got.PagesError, tc.tree)
		})
	}
}

func TestPDFDefaultRejectsUnreadablePage(t *testing.T) {
	for _, tc := range []struct{ name, page string }{
		{"stray closing parenthesis", "BT /F1 12 Tf (Second page text) Tj ) ET"},
		{"font without a size", "BT /F1 Tf (Second page text) Tj ET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := testutil.PDFWithPageStreams(pdfArchiveText, tc.page, "BT /F1 12 Tf (Third page text) Tj ET")
			got := extractPDFBothPaths(t, data)
			require.Empty(t, got.Text)
			require.Contains(t, got.Error, "extractor: pdf: invalid page 2: ")
			require.Contains(t, got.PagesError, "extractor: pdf: invalid page 2: ")
		})
	}
}

// pdfInlineImage returns an inline image with the given filter and encoded data.
func pdfInlineImage(filter string, data []byte) string {
	return "q 8 0 0 8 0 0 cm BI /W 4 /H 4 /BPC 8 /CS /G " + filter + " ID " + string(data) + "\nEI Q"
}

func TestPDFDefaultIgnoresContentWithoutText(t *testing.T) {
	// Raw image data with the operators, brackets and end marker of content.
	raw := []byte("\x00(\x01EI\x02) [<\x8f EI \x80\x81\x82\x83\x84\x85\x86\x87\x88\x89\x8a\x8b\x8c\x8d\x8e\x8f%\x90")
	var flate bytes.Buffer
	writer := zlib.NewWriter(&flate)
	_, err := writer.Write(bytes.Repeat([]byte("(EI) [x] <y> "), 4))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	ascii85Data := make([]byte, ascii85.MaxEncodedLen(16))
	ascii85Data = append(ascii85Data[:ascii85.Encode(ascii85Data, []byte(" EI (x) [y] EI  "))], "~>"...)
	resources := "/XObject << /Damaged 6 0 R /Unknown 7 0 R /NotStream 8 0 R /Odd 9 0 R >> " +
		"/ExtGState << /Number 12 /NoFont << /Font [(font) 12] >> /Width << /LW /Wide >> >>"
	extras := [][]byte{
		[]byte("<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceGray /BitsPerComponent 8 /Length 0 >>\nstream\n\nendstream"),
		[]byte("<< /Type /XObject /Subtype /PS /Length 5 >>\nstream\nshow \nendstream"),
		[]byte("<< /Type /XObject /Subtype /Form >>"),
		pdfForm("/Matrix [1 0 0]", "BT /F1 12 Tf (Form with a damaged matrix) Tj ET"),
	}
	for _, tc := range []struct{ name, content, text, pagesError string }{
		{"damaged image object", "q 8 0 0 8 0 0 cm /Damaged Do Q", "", "image"},
		{"missing object", "/Missing Do", "", "missing or invalid painted object"},
		{"unknown object type", "/Unknown Do", "", "unsupported painted object"},
		{"object without a stream", "/NotStream Do", "", "missing or invalid painted object"},
		{"invalid object operand", "1 Do", "", "invalid painted object reference"},
		{"form matrix", "/Odd Do", "Form with a damaged matrix\n", "invalid form matrix"},
		{"raw inline image", pdfInlineImage("", raw), "", "inline image"},
		{"Flate inline image", pdfInlineImage("/F /Fl", flate.Bytes()), "", "inline image"},
		{"ASCIIHex inline image", pdfInlineImage("/F /AHx", []byte(hex.EncodeToString([]byte(" EI (x) [y] EI  "))+">")), "", "inline image"},
		{"ASCII85 inline image", pdfInlineImage("/F [/A85]", ascii85Data), "", "inline image"},
		{"two inline images", pdfInlineImage("", raw) + " " + pdfInlineImage("/F /AHx", []byte("00ff>")), "", "inline image"},
		{"missing graphics state", "/Missing gs", "", "missing or invalid graphics state"},
		{"graphics state that is not a dictionary", "/Number gs", "", "missing or invalid graphics state"},
		{"graphics state font that is not an object", "/NoFont gs", "", "invalid graphics state font"},
		{"graphics state with an invalid line width", "/Width gs", "", "invalid graphics state line width"},
		{"graphics state operand that is not a name", "1 gs", "", "invalid graphics state operands"},
		{"text operand that is not a string", "BT /F1 12 Tf 5 Tj /Name ' 1 2 3 \" 7 TJ ET", "\n", "invalid text operands"},
		{"text array element that is not a string", "BT /F1 12 Tf [(Kept) /Name (array)] TJ ET", "Keptarray\n", "invalid text array element"},
		{"graphics states nested beyond the limit", strings.Repeat("q ", 70) + strings.Repeat("Q ", 70), "", "maximum graphics state nesting exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := pdfTextFixture(resources, extras, pdfBefore+tc.content+pdfAfter)
			got := extractPDFBothPaths(t, data)
			require.Empty(t, got.Error)
			require.Equal(t, "Text before the content\n"+tc.text+"Text after the content", got.Text)
			require.Contains(t, got.PagesError, tc.pagesError)
		})
	}
}

func TestPDFDefaultKeepsFontAcrossIgnoredContent(t *testing.T) {
	resources := "/ExtGState << /NoFont << /Font [(font) 12] >> >>"
	for _, tc := range []struct{ name, content, want string }{
		// F2 decodes \216 as e with an acute accent, F1 as Z with a caron.
		{"ignored graphics state", `BT /F2 12 Tf /NoFont gs (Caf\216) Tj /Missing gs (Caf\216) Tj ET`, "Caf\u00e9Caf\u00e9"},
		{"state restored past an unsaved level",
			`BT /F1 12 Tf ET q BT /F2 12 Tf ET ` + strings.Repeat("q ", 64) + strings.Repeat("Q ", 64) +
				`BT (Caf\216) Tj ET Q BT (Caf\216) Tj ET`, "Caf\u00e9\nCaf\u017d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := New(FileTypePDF).Extract(t.Context(), bytes.NewReader(pdfTextFixture(resources, nil, tc.content)))
			require.NoError(t, err)
			require.Equal(t, tc.want, text)
		})
	}
}

func TestPDFDefaultReadsUndefinedFonts(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"font missing from the resources", `BT /F9 12 Tf (Undefined font text) Tj ET`, "Undefined font text"},
		{"no font selected", `BT (No font selected text) Tj ET`, "No font selected text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := testutil.PDFWithPageStreams(tc.content)
			got := extractPDFBothPaths(t, data)
			require.Equal(t, pdfResult{Text: tc.want}, got)
			pages, err := ExtractPDFPages(t.Context(), bytes.NewReader(data))
			require.NoError(t, err)
			require.Equal(t, domain.PDFPages{{Number: 1, Evidence: domain.PDFUnreadable}}, pages)
		})
	}
}

func TestPDFDefaultCountsUndecodablePages(t *testing.T) {
	const scan = "<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceGray /BitsPerComponent 8 /Length 1 >>\nstream\n\x00\nendstream"
	data := pdfTextFixture("/XObject << /Scan 6 0 R >>", [][]byte{[]byte(scan)},
		"BT /F1 12 Tf (First page text) Tj ET",
		"BT /F3 12 Tf <00410042> Tj ET",
		"q 612 0 0 792 0 0 cm /Scan Do Q",
		"BT /F1 12 Tf (Fourth page text) Tj /F3 12 Tf <0043> Tj ET",
	)
	text, undecodable, err := extractPDFText(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, "First page text\n\nFourth page text", text)
	require.Equal(t, 1, undecodable)

	text, undecodable, err = extractPDFText(t.Context(), bytes.NewReader(pdfTextFixture("", nil,
		"BT /F3 12 Tf <00410042> Tj ET", "BT /F3 12 Tf <0043> Tj ET")))
	require.ErrorIs(t, err, ErrNoText)
	require.Empty(t, text)
	require.Equal(t, 2, undecodable)
}

func TestPDFDefaultLogsUndecodablePages(t *testing.T) {
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, nil)))
	data := pdfTextFixture("", nil, "BT /F1 12 Tf (First page text) Tj ET", "BT /F3 12 Tf <00410042> Tj ET")
	text, err := New(FileTypePDF).Extract(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, "First page text", text)
	require.Equal(t, 1, strings.Count(logs.String(), "pdf pages have no decodable text"))
	require.Contains(t, logs.String(), `"pages":1`)
	require.NotContains(t, logs.String(), "First page text")
}

// countdownContext reports cancellation once its error has been checked a set
// number of times, so cancellation lands inside a page without timing.
type countdownContext struct {
	context.Context
	remaining atomic.Int64
}

func (c *countdownContext) Deadline() (time.Time, bool) { return time.Now().Add(time.Minute), true }

func (c *countdownContext) Err() error {
	if c.remaining.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestPDFDefaultStopsOnCancel(t *testing.T) {
	const operators = 200_000
	data := generatedPDFForTest(t, "BT /F1 12 Tf "+strings.Repeat("(x) Tj ", operators)+"ET")
	ctx := &countdownContext{Context: t.Context()}
	ctx.remaining.Store(1_000)
	_, err := New(FileTypePDF).Extract(ctx, bytes.NewReader(data))
	require.ErrorIs(t, err, context.Canceled)
	require.Greater(t, ctx.remaining.Load(), int64(-100), "extraction kept running after cancellation")
}

// generatedPDFForTest returns a one-page document with a compressed content
// stream, which keeps large operator counts within the source read budget.
func generatedPDFForTest(t *testing.T, content string) []byte {
	t.Helper()
	var encoded bytes.Buffer
	writer := zlib.NewWriter(&encoded)
	_, err := writer.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return testutil.PDFWithObjects([][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>"),
		append(fmt.Appendf(nil, "<< /Length %d /Filter /FlateDecode >>\nstream\n", encoded.Len()), append(encoded.Bytes(), "\nendstream"...)...),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"),
	})
}

// pdfCompositeFontFixture returns one page that shows hex text in a composite
// font with the given predefined encoding and no Unicode map, selected by Tf or
// by a graphics state.
func pdfCompositeFontFixture(encoding, content string) []byte {
	return testutil.PDFWithObjects([][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R " +
			"/Resources << /Font << /F4 5 0 R >> /ExtGState << /GS4 << /Font [5 0 R 12] >> >> >> >>"),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		fmt.Appendf(nil, "<< /Type /Font /Subtype /Type0 /BaseFont /SimSun /Encoding /%s /DescendantFonts [6 0 R] >>", encoding),
		[]byte("<< /Type /Font /Subtype /CIDFontType0 /BaseFont /SimSun /CIDSystemInfo << /Registry (Adobe) /Ordering (GB1) /Supplement 2 >> >>"),
	})
}

func TestPDFDefaultReadsUnicodeEncodedCompositeFonts(t *testing.T) {
	utf8Hex := func(text string) string { return hex.EncodeToString([]byte(text)) }
	for _, tc := range []struct {
		encoding, hex, want string
	}{
		{"UniGB-UCS2-H", "4E2D658765876863", "中文文档"},
		{"GBK-EUC-H", "D6D0CEC4CEC4BCFE", "中文文件"},
		{"GBK-EUC-V", "D6D0CEC4CEC4BCFE", "中文文件"},
		{"UniJIS-UTF8-H", utf8Hex("日本語の文書"), "日本語の文書"},
		{"UniGB-UTF8-V", utf8Hex("中文文档"), "中文文档"},
		// The library reads these codes as bytes, which are not Unicode text.
		{"Identity-H", "00410042004300440045", ""},
		{"UniJIS-UCS2-H", "65E5672C8A9E", ""},
		{"UniGB-UTF16-H", "4E2D658765876863", ""},
	} {
		for selection, content := range map[string]string{
			"font operator":  "BT /F4 12 Tf <" + tc.hex + "> Tj ET",
			"graphics state": "q /GS4 gs BT <" + tc.hex + "> Tj ET Q",
		} {
			t.Run(tc.encoding+" "+selection, func(t *testing.T) {
				data := pdfCompositeFontFixture(tc.encoding, content)
				text, undecodable, err := extractPDFText(t.Context(), bytes.NewReader(data))
				if tc.want == "" {
					require.ErrorIs(t, err, ErrNoText)
					require.Equal(t, 1, undecodable)
				} else {
					require.NoError(t, err)
					require.Equal(t, 0, undecodable)
				}
				require.Equal(t, tc.want, text)
				pages, err := ExtractPDFPages(t.Context(), bytes.NewReader(data))
				require.NoError(t, err)
				require.Equal(t, domain.PDFPages{{Number: 1, Evidence: domain.PDFUnreadable}}, pages)
			})
		}
	}
}

// pdfMappedFontFixture returns one page whose simple font decodes A and B
// through its Unicode map only. The map has the given number of filters.
func pdfMappedFontFixture(t *testing.T, mapFilters int) []byte {
	t.Helper()
	cmap := pdfASCII85(t, mapFilters, "/CIDInit /ProcSet findresource begin 12 dict begin begincmap "+
		"1 begincodespacerange <00> <FF> endcodespacerange "+
		"2 beginbfchar <41> <4E2D> <42> <6587> endbfchar endcmap CMapName currentdict /CMap defineresource pop end end")
	const content = "BT /F5 12 Tf (ABABABABABAB) Tj ET"
	return testutil.PDFWithObjects([][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F5 5 0 R >> >> >>"),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Mapped /ToUnicode 6 0 R >>"),
		fmt.Appendf(nil, "<< /Length %d /Filter [%s] >>\nstream\n%s\nendstream", len(cmap), strings.Repeat("/ASCII85Decode", mapFilters), cmap),
	})
}

// TestPDFFailsWhenSourceBudgetRunsOut grows the source read budget byte by byte
// until a path succeeds. A read that fails inside the parser, which then treats
// a font map as missing, must fail the document instead of changing its text.
func TestPDFFailsWhenSourceBudgetRunsOut(t *testing.T) {
	data := pdfMappedFontFixture(t, 0)
	for _, pageAware := range []bool{false, true} {
		t.Run(fmt.Sprint("page aware ", pageAware), func(t *testing.T) {
			wantPages, wantText, _, err := extractPDF(t.Context(), bytes.NewReader(data), pageAware, pdfSourceBudget, pdf.Limits{})
			require.NoError(t, err)
			if !pageAware {
				require.Equal(t, strings.Repeat("中文", 6), wantText)
			}
			for budget := int64(0); budget < pdfSourceBudget; budget++ {
				pages, text, _, err := extractPDF(t.Context(), bytes.NewReader(data), pageAware, budget, pdf.Limits{})
				if err != nil {
					continue
				}
				require.Equal(t, wantText, text, "source budget %d", budget)
				require.Equal(t, wantPages, pages, "source budget %d", budget)
				return
			}
			t.Fatal("no budget below the default succeeded")
		})
	}
}

func TestPDFFormNestingLimit(t *testing.T) {
	// nested returns a page that draws forms nested to the given depth, the
	// innermost of which shows text.
	nested := func(depth int) []byte {
		forms := make([][]byte, depth)
		for i := range forms {
			if i == depth-1 {
				forms[i] = pdfForm("/Resources << /Font << /F1 3 0 R >> >>", "BT /F1 12 Tf (Innermost form text) Tj ET")
			} else {
				forms[i] = pdfForm(fmt.Sprintf("/Resources << /XObject << /Next %d 0 R >> >>", i+6), "/Next Do")
			}
		}
		return testutil.PDFWithPageResources([]string{"/Next Do"}, "/Next 5 0 R", forms)
	}
	const nestingError = "extractor: pdf: invalid page 1: maximum form nesting exceeded"
	for _, tc := range []struct {
		name, want, error string
		data              []byte
	}{
		{"form drawing itself", "", nestingError, testutil.PDFWithPageResources([]string{"/Self Do"}, "/Self 5 0 R",
			[][]byte{pdfForm("/Resources << /XObject << /Self 5 0 R >> >>", "/Self Do")})},
		{"form drawing itself on its resources", "", nestingError, testutil.PDFWithPageResources([]string{"/Self Do"}, "/Self 5 0 R",
			[][]byte{pdfForm("", "/Self Do /Self Do")})},
		{"16 nested forms", "Innermost form text", "", nested(16)},
		{"17 nested forms", "", nestingError, nested(17)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, tc.data)
			require.Equal(t, pdfResult{Text: tc.want, Error: tc.error, PagesText: tc.want, PagesError: tc.error}, got)
		})
	}
}
