package extractor

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/ledongthuc/pdf"
	"github.com/stretchr/testify/require"
)

// pdfFontValues reads font dictionaries that the catalog of a document names.
func pdfFontValues(t *testing.T, fonts map[string]string) map[string]pdf.Value {
	t.Helper()
	objects := [][]byte{nil}
	var names strings.Builder
	for name, font := range fonts {
		objects = append(objects, []byte(font))
		fmt.Fprintf(&names, "/%s %d 0 R ", name, len(objects))
	}
	objects[0] = fmt.Appendf(nil, "<< /Type /Catalog /Fonts << %s>> >>", names.String())
	data := testutil.PDFWithObjects(objects)
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	values := make(map[string]pdf.Value, len(fonts))
	for name := range fonts {
		values[name] = reader.Trailer().Key("Root").Key("Fonts").Key(name)
		require.Equal(t, pdf.Dict, values[name].Kind(), name)
	}
	return values
}

func TestPDFFontWidths(t *testing.T) {
	type sample struct {
		raw, decoded string
		em           float64
	}
	for _, tc := range []struct {
		name, font string
		known      bool
		space      float64
		samples    []sample
	}{
		{"Type1 widths with a missing width", "<< /Subtype /Type1 /BaseFont /Custom /FirstChar 32 /Widths [250 600 700] /FontDescriptor << /MissingWidth 400 >> >>",
			true, 0.25, []sample{{` !"#`, ` !"#`, 1.95}}},
		{"TrueType widths", "<< /Subtype /TrueType /BaseFont /Custom /FirstChar 65 /Widths [722 667] >>",
			true, pdfDefaultSpace, []sample{{"AB", "AB", 1.389}, {"C", "C", 0}}},
		{"MMType1 widths", "<< /Subtype /MMType1 /BaseFont /Custom /FirstChar 32 /Widths [300 500] >>",
			true, 0.3, []sample{{"! ", "! ", 0.8}}},
		{"missing widths", "<< /Subtype /TrueType /BaseFont /Unlisted >>",
			false, pdfDefaultSpace, []sample{{"ab", "ab", 1}}},
		{"first code below 0", "<< /Subtype /Type1 /BaseFont /Unlisted /FirstChar -1 /Widths [500] >>",
			false, pdfDefaultSpace, nil},
		{"first code above 255", "<< /Subtype /Type1 /BaseFont /Unlisted /FirstChar 256 /Widths [500] >>",
			false, pdfDefaultSpace, nil},
		{"standard font with an unusable first code", "<< /Subtype /Type1 /BaseFont /Times-Bold /FirstChar 300 /Widths [1] >>",
			true, 0.25, []sample{{"W", "W", 1}}},
		{"Helvetica", "<< /Subtype /Type1 /BaseFont /Helvetica >>", true, 0.278, []sample{{"Wi", "Wi", 1.166}, {"\xe9", "é", 0.5}}},
		{"Helvetica-Bold", "<< /Subtype /Type1 /BaseFont /Helvetica-Bold >>", true, 0.278, []sample{{"Wi", "Wi", 1.222}}},
		{"Helvetica-Oblique", "<< /Subtype /Type1 /BaseFont /Helvetica-Oblique >>", true, 0.278, []sample{{"Wi", "Wi", 1.166}}},
		{"Helvetica-BoldOblique", "<< /Subtype /Type1 /BaseFont /Helvetica-BoldOblique >>", true, 0.278, []sample{{"Wi", "Wi", 1.222}}},
		{"Times-Roman", "<< /Subtype /Type1 /BaseFont /Times-Roman >>", true, 0.25, []sample{{"Wi", "Wi", 1.222}}},
		{"Times-Bold", "<< /Subtype /Type1 /BaseFont /Times-Bold >>", true, 0.25, []sample{{"Wi", "Wi", 1.278}}},
		{"Times-Italic", "<< /Subtype /Type1 /BaseFont /Times-Italic >>", true, 0.25, []sample{{"Wi", "Wi", 1.111}}},
		{"Times-BoldItalic", "<< /Subtype /Type1 /BaseFont /Times-BoldItalic >>", true, 0.25, []sample{{"Wi", "Wi", 1.167}}},
		{"Courier", "<< /Subtype /Type1 /BaseFont /Courier-BoldOblique >>", true, 0.6, []sample{{"Wi\xe9", "Wié", 1.8}}},
		{"Type3 scaled by its matrix", "<< /Subtype /Type3 /FontMatrix [0.002 0 0 0.002 0 0] /FirstChar 32 /Widths [200 500] >>",
			true, 0.4, []sample{{"!", "!", 1}}},
		{"Type3 with a zero matrix", "<< /Subtype /Type3 /FontMatrix [0 0 0 0 0 0] /FirstChar 32 /Widths [200 500] >>",
			false, pdfDefaultSpace, nil},
		{"Type3 without a matrix", "<< /Subtype /Type3 /FirstChar 32 /Widths [200 500] >>",
			false, pdfDefaultSpace, nil},
		{"space width too small", "<< /Subtype /Type1 /BaseFont /Custom /FirstChar 32 /Widths [20] >>", true, pdfDefaultSpace, nil},
		{"space width too large", "<< /Subtype /Type1 /BaseFont /Custom /FirstChar 32 /Widths [1200] >>", true, pdfDefaultSpace, nil},
		{"composite widths as a list", "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /DW 800 /W [10 [100 200 300]] >>] >>",
			true, pdfDefaultSpace, []sample{{"\x00\x0a\x00\x0c\x00\x0d", "", 1.2}}},
		{"composite widths as a range", "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /W [10 20 450] >>] >>",
			true, pdfDefaultSpace, []sample{{"\x00\x0f\x00\x15", "", 1.45}}},
		{"UniGB-UCS2-H codes map to CIDs", "<< /Subtype /Type0 /Encoding /UniGB-UCS2-H /DescendantFonts [<< /DW 1000 /W [1 95 500] >>] >>",
			true, pdfDefaultSpace, []sample{{"\x00\x61\x00\x41", "aA", 1}, {"\x00\x20\x00\x7e", " ~", 1}, {"\x4e\x2d", "中", 1}, {"\x00\x1f\x00\x7f", "", 2}}},
		{"UniGB-UCS2-H widths in a list", "<< /Subtype /Type0 /Encoding /UniGB-UCS2-H /DescendantFonts [<< /DW 1000 /W [34 [250 750]] >>] >>",
			true, pdfDefaultSpace, []sample{{"\x00\x41\x00\x42", "AB", 1}}},
		{"composite widths in both forms", "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /W [20 [300 400] 1 [100] 5 9 200] >>] >>",
			true, pdfDefaultSpace, []sample{{"\x00\x01\x00\x02\x00\x07\x00\x15", "", 1.7}}},
		{"composite font with another encoding", "<< /Subtype /Type0 /Encoding /UniJIS-UCS2-H /DescendantFonts [<< /W [0 65535 500] >>] >>",
			false, pdfDefaultSpace, []sample{{"\x65\xe5\x67\x2c", "日本", 1}}},
		{"composite widths with a malformed entry", "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /W [1 [100] (x)] >>] >>",
			false, pdfDefaultSpace, nil},
		{"composite range that ends before it starts", "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /W [9 5 100] >>] >>",
			false, pdfDefaultSpace, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			numbers := maxPDFWidthNumbers
			font := newPDFFont(pdfFontValues(t, map[string]string{"F": tc.font})["F"], true, &numbers)
			require.Equal(t, tc.known, font.known)
			require.InDelta(t, tc.space, font.space, 1e-9)
			for _, s := range tc.samples {
				_, em, _ := font.advance(s.raw, s.decoded)
				require.InDelta(t, s.em, em, 1e-9, "%q", s.raw)
			}
		})
	}
}

// pdfWidthList returns a /W list of count numbers that starts at code 0.
func pdfWidthList(count int) string {
	return "0 [" + strings.Repeat("500 ", count-1) + "]"
}

func TestPDFFontWidthLimit(t *testing.T) {
	t.Run("a range over all codes is one entry", func(t *testing.T) {
		numbers := maxPDFWidthNumbers
		value := pdfFontValues(t, map[string]string{"F": "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /W [0 65535 500] >>] >>"})["F"]
		font := newPDFFont(value, true, &numbers)
		require.True(t, font.known)
		require.Len(t, font.wide, 1)
		require.Equal(t, maxPDFWidthNumbers-3, numbers)
		require.InDelta(t, 0.5, font.width(0xFFFF), 1e-9)
	})
	t.Run("the limit holds across fonts", func(t *testing.T) {
		numbers := maxPDFWidthNumbers
		fonts := map[string]string{}
		for _, name := range []string{"A", "B", "C", "D"} {
			list := pdfWidthList(30_000)
			if name == "D" {
				list = "0 [500]"
			}
			fonts[name] = "<< /Subtype /Type0 /Encoding /Identity-H /DescendantFonts [<< /W [" + list + "] >>] >>"
		}
		values := pdfFontValues(t, fonts)
		for _, want := range []struct {
			name  string
			known bool
		}{{"A", true}, {"B", true}, {"C", false}, {"D", false}} {
			require.Equal(t, want.known, newPDFFont(values[want.name], true, &numbers).known, want.name)
		}
		require.Zero(t, numbers)
	})
}
