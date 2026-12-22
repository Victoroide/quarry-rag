package extractor

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/pdf"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const pdfArchiveText = "BT /F1 12 Tf (Archive operating hours.) Tj ET "

type pdfResult struct {
	Text, Error           string // default extraction
	PagesText, PagesError string // page-aware extraction
}

func extractPDFBothPaths(t *testing.T, data []byte) pdfResult {
	t.Helper()
	var result pdfResult
	var err error
	if result.Text, err = New(FileTypePDF).Extract(t.Context(), bytes.NewReader(data)); err != nil {
		result.Error = err.Error()
	}
	pages, err := ExtractPDFPages(t.Context(), bytes.NewReader(data))
	if err != nil {
		result.PagesError = err.Error()
	}
	result.PagesText = pages.Text()
	return result
}

func pdfWithContentArray(streams ...string) []byte {
	objects := [][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [4 0 R] /Count 1 >>"),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"),
		nil,
	}
	var contents strings.Builder
	for _, stream := range streams {
		objects = append(objects, fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
		fmt.Fprintf(&contents, "%d 0 R ", len(objects))
	}
	objects[3] = fmt.Appendf(nil, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents [%s] /Resources << /Font << /F1 3 0 R >> >> >>", contents.String())
	return testutil.PDFWithObjects(objects)
}

func TestPDFContentArrays(t *testing.T) {
	for _, tc := range []struct {
		name, want, pagesError string
		streams                []string
	}{
		{"between operators", "Opening hours\nClosing hours", "", []string{"BT /F1 12 Tf (Opening hours) Tj", "ET BT (Closing hours) Tj ET"}},
		{"between operand and operator", "Opening hours", "", []string{"BT /F1 12 Tf 72 700", "Td (Opening hours) Tj ET"}},
		{"between operator and operand", "Opening hours", "", []string{"BT /F1 12 Tf", "72 700 Td (Opening hours) Tj ET"}},
		{"after a comment", "Opening hours", "", []string{"BT /F1 12 Tf (Opening) Tj % note", "( hours) Tj\nET"}},
		{"after a line break", "Opening hours", "", []string{"BT /F1 12 Tf (Opening) Tj\n", "( hours) Tj ET"}},
		{"unused objects and states", "Opening hours", "invalid graphics state", []string{"BT /F1 12 Tf /Missing gs (Opening hours) Tj", "ET /Missing Do"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, pdfWithContentArray(tc.streams...))
			require.Empty(t, got.Error)
			require.Equal(t, tc.want, got.Text)
			if tc.pagesError != "" {
				require.Contains(t, got.PagesError, tc.pagesError)
				return
			}
			require.Empty(t, got.PagesError)
			require.Equal(t, tc.want, got.PagesText)
		})
	}
}

// TestPDFKeepsTextOfDamagedContent reads the text of damaged content that the
// parser can still read, and fails on a page that it cannot read.
func TestPDFKeepsTextOfDamagedContent(t *testing.T) {
	const first, second = "Archive operating hours.", "Second page with text"
	image := "q 612 0 0 792 0 0 cm BI /W 16 /H 32 /BPC 1 /CS /G ID " + strings.Repeat("\x81\x86\x8b\x90", 16)
	for _, tc := range []struct {
		name, text, textError, pagesText, pagesError string
		data                                         []byte
	}{
		{"word after the last operator", "", "invalid page 2: invalid content: cannot begin", "", "begin", testutil.PDFWithPageStreams(pdfArchiveText, "BT /F1 12 Tf (Second page with text) Tj ET begin")},
		{"image data before its end marker", "", "invalid page 2: inline image", "", "inline image", testutil.PDFWithPageStreams(pdfArchiveText, image+"EI\nQ\n")},
		{"image data with its end marker", first, "", "", "inline image", testutil.PDFWithPageStreams(pdfArchiveText, image+"\nEI\nQ\n")},
		{"unfinished dictionary", first + "\n\n" + second, "", first + "\n\n" + second, "", testutil.PDFWithPageStreams(pdfArchiveText, "BT /F1 12 Tf (Second page with text) Tj ET /Span << /Lang (en)")},
		{"unfinished string on the only page", first, "", first, "", testutil.PDFWithPageStreams(pdfArchiveText + "BT (trunc")},
		{"unfinished string on a later page", first + "\n\n" + second, "", first + "\n\n" + second, "", testutil.PDFWithPageStreams(pdfArchiveText, "BT /F1 12 Tf (Second page with text) Tj ET BT (trunc")},
		{"graphics states across streams", first, "", "", "maximum graphics state nesting", pdfWithContentArray(strings.Repeat("q ", 70)+"q", pdfArchiveText, strings.Repeat("Q ", 71))},
		{"missing font across streams", first, "", "", "", pdfWithContentArray("q", "BT /F9 12 Tf (Archive operating hours.) Tj ET", "Q")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPDFBothPaths(t, tc.data)
			require.Equal(t, tc.text, got.Text)
			if tc.textError == "" {
				require.Empty(t, got.Error)
			} else {
				require.Contains(t, got.Error, tc.textError)
			}
			require.Equal(t, tc.pagesText, got.PagesText)
			if tc.pagesError == "" {
				require.Empty(t, got.PagesError)
			} else {
				require.Contains(t, got.PagesError, tc.pagesError)
			}
		})
	}
}

func readPDFTextOnly(t *testing.T, data string, limit int) (string, error) {
	t.Helper()
	content := &pdfContent{}
	content.file.WriteString(pdfContentHead + data + "\n")
	paint := pdfPaint{textOnly: true, limit: limit}
	budget := int64(8 << 20)
	err := paint.inspect(t.Context(), content, pdf.Value{}, &budget, 0, paint.pageState())
	return paint.text.String(), err
}

func TestPDFTextOnlyStopsAtLimit(t *testing.T) {
	_, err := readPDFTextOnly(t, "BT (abc) Tj (def) Tj (ghi) Tj ET", 6)
	require.ErrorIs(t, err, ErrContentTooLarge)
	_, err = readPDFTextOnly(t, "BT [(abc) (def) (ghi)] TJ ET", 6)
	require.ErrorIs(t, err, ErrContentTooLarge)
	text, err := readPDFTextOnly(t, "BT (abc) Tj (def) Tj ET", 7)
	require.NoError(t, err)
	require.Equal(t, "\nabcdef", text)
}

func TestPDFTextOnlyReadsTextOperators(t *testing.T) {
	text, err := readPDFTextOnly(t, `BT (a) Tj T* (b) ' 0 0 (c) " [(d) -250 (e)] TJ ET`, maxPDFPageText)
	require.NoError(t, err)
	require.Equal(t, "\na\n\nb\ncde", text)
	for _, content := range []string{`BT 0 (a) " ET`, `BT /F1 0 (a) " ET`, `BT (a) (b) Tj ET`, `BT 12 Tf ET`, `BT Tj ET`, `BT (a) (b) TJ ET`} {
		_, err = readPDFTextOnly(t, content, maxPDFPageText)
		require.ErrorContains(t, err, "invalid", content)
	}
}
