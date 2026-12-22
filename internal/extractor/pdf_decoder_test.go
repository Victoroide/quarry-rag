package extractor

import (
	"bytes"
	"context"
	"encoding/ascii85"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/pdf"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const pdfFontMapStart = `/CIDInit /ProcSet findresource begin 12 dict begin begincmap
/CIDSystemInfo << /Registry (Adobe Systems) /Ordering (UCS and more) /Supplement 0 >> def
/CMapName /Adobe-Identity-UCS def /CMapType 2 def
`

const pdfFontMapEnd = "\nendcmap CMapName currentdict /CMap defineresource pop end end"

// pdfWithFont returns a document whose page shows content in the font F1.
func pdfWithFont(font, fontMap, content string) []byte {
	return testutil.PDFWithObjects([][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [4 0 R] /Count 1 >>"),
		fmt.Appendf(nil, "<< /Type /Font /BaseFont /Sample %s >>", font),
		[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R /Resources << /Font << /F1 3 0 R >> >> >>"),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(fontMap), fontMap),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	})
}

func pdfPageResources(t *testing.T, font, fontMap string) pdf.Value {
	t.Helper()
	data := pdfWithFont(font, fontMap, "BT ET")
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	return reader.Page(1).Resources()
}

const pdfMappedFont = "/Subtype /Type1 /ToUnicode 5 0 R"

func TestPDFFontMapReplacementLimit(t *testing.T) {
	const codes = "1 begincodespacerange <00> <ff> endcodespacerange\n"
	for _, tc := range []struct {
		name, entries string
		refused       bool
	}{
		{"hexadecimal", "1 beginbfchar <61> <0041004200430044> endbfchar", false},
		{"long hexadecimal", "1 beginbfchar <61> <004100420043004400> endbfchar", true},
		{"hexadecimal with other white space", "1 beginbfchar <61> <0041004200430044\x0000> endbfchar", true},
		{"literal", `1 beginbfchar <61> (\000A\000B\000C\000D) endbfchar`, false},
		{"long literal", `1 beginbfchar <61> (\000A\000B\000C\000D\000) endbfchar`, true},
		{"not the last entry", `2 beginbfchar <61> (\000A\000B\000C\000D\000) <62> (\000B) endbfchar`, true},
		{"range", `1 beginbfrange <61> <62> (\000A\000B\000C\000D) endbfrange`, false},
		{"long range", `1 beginbfrange <61> <62> (\000A\000B\000C\000D\000) endbfrange`, true},
		{"not the last range", `2 beginbfrange <61> <61> (\000A\000B\000C\000D\000) <62> <62> (\000B) endbfrange`, true},
		{"array", `1 beginbfrange <61> <62> [(\000A\000B\000C\000D) (\000B)] endbfrange`, false},
		{"long array", `1 beginbfrange <61> <62> [(\000A) (\000A\000B\000C\000D\000)] endbfrange`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, pdfWithFont(pdfMappedFont, pdfFontMapStart+codes+tc.entries+pdfFontMapEnd, "BT /F1 12 Tf (aaaa) Tj ET"))
			if tc.refused {
				require.Contains(t, got.Error, "maximum font map character size exceeded")
				require.Contains(t, got.PagesError, "maximum font map character size exceeded")
				return
			}
			require.Equal(t, pdfResult{Text: "ABCDABCDABCDABCD", PagesText: "ABCDABCDABCDABCD"}, got)
		})
	}
}

// TestPDFTextLimitWithinOperator decodes strings whose text passes a small
// limit and expects at most one piece of text beyond it.
func TestPDFTextLimitWithinOperator(t *testing.T) {
	const limit, pieceText = 1000, 4 * pdfTextPiece
	mapped := pdfPageResources(t, pdfMappedFont, `1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <61> (\000A\000B\000C\000D) endbfchar`)
	for name, content := range map[string]string{
		"Tj": "(" + strings.Repeat("a", 4000) + ") Tj",
		"'":  "(" + strings.Repeat("a", 4000) + ") '",
		`"`:  "0 0 (" + strings.Repeat("a", 4000) + `) "`,
		"TJ": "[" + strings.Repeat("("+strings.Repeat("a", 40)+") -250 ", 100) + "] TJ",
	} {
		t.Run(name, func(t *testing.T) {
			content = "BT /F1 12 Tf " + content + " ET\n"
			read := func() *pdfContent {
				c := &pdfContent{}
				c.file.WriteString(pdfContentHead + content)
				return c
			}
			for _, textOnly := range []bool{true, false} {
				budget := int64(1 << 20)
				paint := pdfPaint{textOnly: textOnly, limit: limit}
				err := paint.inspect(t.Context(), read(), mapped, &budget, 0, paint.pageState())
				require.ErrorIs(t, err, ErrContentTooLarge)
				require.LessOrEqual(t, paint.text.Len()+paint.layout.line.Len(), limit+pieceText)
			}
		})
	}
}

// TestPDFDecoderPiecesKeepText compares strings decoded in pieces with the same
// strings decoded whole.
func TestPDFDecoderPiecesKeepText(t *testing.T) {
	const entries = `3 beginbfchar <41> <0058> <8141> <4E00> <8241> (\330\075\336\000) endbfchar
2 beginbfrange <30> <39> <0030> <8150> <8160> <4E10> endbfrange`
	for _, tc := range []struct{ name, font, fontMap string }{
		{"codes of one and two bytes", pdfMappedFont, pdfFontMapStart + `2 begincodespacerange <00> <7f> <8140> <9ffc> endcodespacerange ` + entries + pdfFontMapEnd},
		{"codes in literal notation", pdfMappedFont, `2 begincodespacerange (\000) (\177) (\201\100) (\237\374) endcodespacerange ` + entries},
		{"codes of two bytes", "/Subtype /Type0 /Encoding /Identity-H /ToUnicode 5 0 R", pdfFontMapStart + "1 begincodespacerange <0000> <ffff> endcodespacerange " + entries + pdfFontMapEnd},
		{"no codes", pdfMappedFont, entries},
		{"unreadable map", pdfMappedFont, "1 begincodespacerange <00> endcodespacerange"},
		{"differences", "/Subtype /Type1 /Encoding << /Differences [65 /B 129 /eacute /Euro] >>", ""},
		{"named encoding", "/Subtype /Type1 /Encoding /MacRomanEncoding", ""},
		{"two-byte encoding", "/Subtype /Type0 /Encoding /GBK-EUC-H", ""},
		{"no encoding", "/Subtype /Type1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			font := newPDFDecoder(pdfPageResources(t, tc.font, tc.fontMap).Key("Font").Key("F1"))
			state := uint32(1)
			for n := range 400 {
				raw := make([]byte, n)
				for i := range raw {
					state = state*1664525 + 1013904223
					raw[i] = "A09\x81\x82\x41\x55\xc3\xa9\xff\x00"[state>>16%11]
				}
				var text strings.Builder
				require.NoError(t, font.decode(t.Context(), string(raw), func(part string) error {
					for _, r := range part {
						text.WriteRune(r)
					}
					return nil
				}))
				require.Equal(t, string([]rune(font.encoding.Decode(string(raw)))), text.String(), "%x", raw)
			}
		})
	}
}

func TestPDFFontMapResources(t *testing.T) {
	const (
		resource = "/CIDInit /ProcSet findresource begin "
		text     = "AAAAAAAAAAAA"
		entries  = "1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <61> "
	)
	for _, tc := range []struct{ name, fontMap, wantText, wantFail string }{
		{"one", resource + "begincmap " + entries + "<0041> endbfchar endcmap end", text, ""},
		{"names stay in their resource", resource + "/endbfchar 0 def end " + resource + "begincmap " + entries + "<0041> endbfchar endcmap end", text, ""},
		{"replacement after another resource", resource + "/endbfchar 0 def end " + resource + "begincmap " + entries + `(\000A\000B\000C\000D\000E) endbfchar endcmap end`, "", "maximum font map character size exceeded"},
		{"own resource operator", "1 dict resource " + resource + "begincmap " + entries + "<0041> endbfchar endcmap end", text, ""},
		{"at the limit", strings.Repeat(resource+"end ", maxPDFFontMapResources-1) + "begincmap " + entries + "<0041> endbfchar endcmap", text, ""},
		{"above the limit", strings.Repeat(resource+"end ", maxPDFFontMapResources) + "begincmap " + entries + "<0041> endbfchar endcmap", "", "maximum font map resource count exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, pdfWithFont(pdfMappedFont, tc.fontMap, "BT /F1 12 Tf (aaaaaaaaaaaa) Tj ET"))
			require.Equal(t, tc.wantText, got.Text)
			require.Equal(t, tc.wantText, got.PagesText)
			if tc.wantFail == "" {
				require.Empty(t, got.Error)
				require.Empty(t, got.PagesError)
				return
			}
			require.Contains(t, got.Error, tc.wantFail)
			require.Contains(t, got.PagesError, tc.wantFail)
		})
	}
}

func TestPDFDecoderStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	font := newPDFDecoder(pdfPageResources(t, "/Subtype /Type1 /Encoding << /Differences [65 /B] >>", "").Key("Font").Key("F1"))
	parts := 0
	err := font.decode(ctx, strings.Repeat("A", 4*pdfTextPiece), func(string) error {
		parts++
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, parts)
}

func TestPDFTextLossWithinLongString(t *testing.T) {
	font := newPDFDecoder(pdfPageResources(t, pdfMappedFont, "1 begincodespacerange <00> <ff> endcodespacerange 2 beginbfchar <61> <> <62> <0042> endbfchar").Key("Font").Key("F1"))
	empty := strings.Repeat("a", 2*pdfTextPiece)
	for raw, loss := range map[string]bool{empty: true, empty + "b": false, "b" + empty: false} {
		paint := pdfPaint{limit: maxPDFPageText}
		state := paint.pageState()
		state.font = &pdfFont{encoder: font, space: pdfDefaultSpace}
		require.NoError(t, paint.decodeText(t.Context(), raw, &state))
		require.Equal(t, loss, paint.decodingLoss)
	}
}

func TestPDFStreamFilterLimit(t *testing.T) {
	encode := func(data string, filters int) string {
		for range filters {
			var out bytes.Buffer
			w := ascii85.NewEncoder(&out)
			_, err := w.Write([]byte(data))
			require.NoError(t, err)
			require.NoError(t, w.Close())
			data = out.String() + "~>"
		}
		return fmt.Sprintf("<< /Filter [%s] /Length %d >>\nstream\n%s\nendstream", strings.Repeat("/ASCII85Decode ", filters), len(data), data)
	}
	const fontMap = "1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <61> <0041> endbfchar"
	for _, tc := range []struct {
		name               string
		content, mapped    int
		wantText, wantFail string
	}{
		{"within the limit", maxPDFStreamFilters, maxPDFStreamFilters, "AAAAAAAAAAAA", ""},
		{"content stream", maxPDFStreamFilters + 1, 1, "", "maximum stream filter count exceeded"},
		{"font map", 1, maxPDFStreamFilters + 1, "", "maximum stream filter count exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, testutil.PDFWithObjects([][]byte{
				[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
				[]byte("<< /Type /Pages /Kids [4 0 R] /Count 1 >>"),
				[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Sample /ToUnicode 5 0 R >>"),
				[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R /Resources << /Font << /F1 3 0 R >> >> >>"),
				[]byte(encode(fontMap, tc.mapped)),
				[]byte(encode("BT /F1 12 Tf (aaaaaaaaaaaa) Tj ET", tc.content)),
			}))
			require.Equal(t, tc.wantText, got.Text)
			require.Equal(t, tc.wantText, got.PagesText)
			require.Contains(t, got.Error, tc.wantFail)
			require.Contains(t, got.PagesError, tc.wantFail)
		})
	}
}
