package extractor

import (
	"bytes"
	"encoding/ascii85"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pdf"
)

const objectStreamText = "Text of an object stream document"

// pdfASCII85 applies the ASCII85 filter to data the given number of times.
func pdfASCII85(t *testing.T, filters int, data string) string {
	t.Helper()
	for range filters {
		var encoded strings.Builder
		w := ascii85.NewEncoder(&encoded)
		_, err := io.WriteString(w, data)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		data = encoded.String() + "~>"
	}
	return data
}

// objectStreamPDF returns a document that keeps its catalog, page tree, font
// and pages in an object stream. The two filter counts are those of that stream
// and of the cross-reference stream.
func objectStreamPDF(t *testing.T, pages, objectFilters, xrefFilters int) []byte {
	t.Helper()
	// The page objects follow object 3, and the page contents follow the pages.
	const firstPage = 4
	firstContent := firstPage + pages
	objectStream := firstContent + pages
	xrefStream := objectStream + 1
	var kids strings.Builder
	for i := range pages {
		fmt.Fprintf(&kids, "%d 0 R ", firstPage+i)
	}
	objects := []string{
		"<</Type/Catalog/Pages 2 0 R>>",
		fmt.Sprintf("<</Type/Pages/Kids[%s]/Count %d>>", kids.String(), pages),
		"<</Type/Font/Subtype/Type1/BaseFont/Helvetica/Encoding/WinAnsiEncoding>>",
	}
	for i := range pages {
		objects = append(objects, fmt.Sprintf("<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Resources<</Font<</F1 3 0 R>>>>/Contents %d 0 R>>", firstContent+i))
	}
	var header, body, rows strings.Builder
	rows.WriteString("00000000")
	for i, object := range objects {
		fmt.Fprintf(&header, "%d %d ", i+1, body.Len())
		body.WriteString(object + " ")
		fmt.Fprintf(&rows, "02%04x%02x", objectStream, i)
	}

	var file bytes.Buffer
	file.WriteString("%PDF-1.5\n")
	writeStream := func(number, filters int, dictionary, data string) {
		data = pdfASCII85(t, filters, data)
		fmt.Fprintf(&file, "%d 0 obj\n<<%s/Length %d/Filter[%s]>>\nstream\n%s\nendstream\nendobj\n",
			number, dictionary, len(data), strings.Repeat("/ASCII85Decode", filters), data)
	}
	for i := range pages {
		fmt.Fprintf(&rows, "01%04x00", file.Len())
		writeStream(firstContent+i, 0, "", "BT /F1 12 Tf 72 720 Td ("+objectStreamText+") Tj ET")
	}
	fmt.Fprintf(&rows, "01%04x00", file.Len())
	writeStream(objectStream, objectFilters, fmt.Sprintf("/Type/ObjStm/N %d/First %d", len(objects), header.Len()), header.String()+body.String())
	start := file.Len()
	fmt.Fprintf(&rows, "01%04x00", start)
	table, err := hex.DecodeString(rows.String())
	require.NoError(t, err)
	writeStream(xrefStream, xrefFilters, fmt.Sprintf("/Type/XRef/Size %d/W[1 2 1]/Root 1 0 R", xrefStream+1), string(table))
	fmt.Fprintf(&file, "startxref\n%d\n%%%%EOF\n", start)
	return file.Bytes()
}

func TestExtractPDFObjectStream(t *testing.T) {
	data := objectStreamPDF(t, 1, pdf.MaxStreamFilters, pdf.MaxStreamFilters)
	text, err := (&pdfExtractor{}).Extract(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, objectStreamText, text)

	pages, err := ExtractPDFPages(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	require.Len(t, pages, 1)
	require.Equal(t, text, strings.TrimSpace(pages[0].Text))
}

func TestExtractPDFReportsStructureLimit(t *testing.T) {
	tests := []struct {
		name                       string
		objectFilters, xrefFilters int
	}{
		{"while opening", 0, pdf.MaxStreamFilters + 1},
		{"while reading the page list", pdf.MaxStreamFilters + 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := objectStreamPDF(t, 1, tt.objectFilters, tt.xrefFilters)
			text, err := (&pdfExtractor{}).Extract(t.Context(), bytes.NewReader(data))
			require.ErrorIs(t, err, pdf.ErrLimitExceeded)
			require.NotContains(t, err.Error(), "invalid document")
			require.Empty(t, text)

			pages, err := ExtractPDFPages(t.Context(), bytes.NewReader(data))
			require.ErrorIs(t, err, pdf.ErrLimitExceeded)
			require.NotContains(t, err.Error(), "invalid document")
			require.Empty(t, pages)
		})
	}
}

// TestExtractPDFLimitAfterText finds the lowest total of loaded objects that
// reads both pages. Pages are read in order, so one byte less is exceeded on the
// second page, after the first one returned its text.
func TestExtractPDFLimitAfterText(t *testing.T) {
	data := objectStreamPDF(t, 2, 0, 0)
	for _, pageAware := range []bool{false, true} {
		t.Run(fmt.Sprint("page aware ", pageAware), func(t *testing.T) {
			extract := func(total int64) (domain.PDFPages, string, int, error) {
				return extractPDF(t.Context(), bytes.NewReader(data), pageAware, pdfSourceBudget, pdf.Limits{ObjectBytes: total})
			}
			total := int64(1)
			pages, text, _, err := extract(total)
			require.Error(t, err)
			for err != nil && total < pdfSourceBudget {
				total++
				pages, text, _, err = extract(total)
			}
			require.NoError(t, err)
			if pageAware {
				require.Len(t, pages, 2)
				require.Equal(t, objectStreamText, strings.TrimSpace(pages[1].Text))
			} else {
				require.Equal(t, objectStreamText+"\n\n"+objectStreamText, text)
			}

			pages, text, undecodable, err := extract(total - 1)
			require.ErrorIs(t, err, pdf.ErrLimitExceeded)
			require.NotContains(t, err.Error(), "invalid")
			require.Empty(t, pages)
			require.Empty(t, text)
			require.Zero(t, undecodable)
		})
	}
}

// TestPDFLimitReplacesSuccessfulResult reaches a limit in a font map. The parser
// discards that failure and decodes without the map, so pages could still
// succeed. The limit error must replace what they returned on both paths.
func TestPDFLimitReplacesSuccessfulResult(t *testing.T) {
	data := pdfMappedFontFixture(t, 2)
	text, err := (&pdfExtractor{}).Extract(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("中文", 6), text)

	reader, err := pdf.NewReaderLimits(bytes.NewReader(data), int64(len(data)), pdf.Limits{StreamFilters: 1})
	require.NoError(t, err)
	font := pdf.Font{V: reader.Trailer().Key("Root").Key("Pages").Key("Kids").Index(0).Key("Resources").Key("Font").Key("F5")}
	require.NoError(t, reader.LimitError())
	require.Equal(t, "AB", font.Encoder().Decode("AB"), "the parser discards the failure")
	require.ErrorIs(t, reader.LimitError(), pdf.ErrLimitExceeded)

	for _, tt := range []struct {
		name  string
		pages domain.PDFPages
		text  string
	}{
		{"default", nil, "AB"},
		{"page aware", domain.PDFPages{{Number: 1, Evidence: domain.PDFEmbedded, Text: "AB"}}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pages, text, undecodable, err := pdfLimitResult(reader, tt.pages, tt.text, 1, nil)
			require.ErrorIs(t, err, pdf.ErrLimitExceeded)
			require.Empty(t, pages)
			require.Empty(t, text)
			require.Zero(t, undecodable)
		})
	}
}
