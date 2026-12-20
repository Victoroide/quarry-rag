package extractor

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/stretchr/testify/require"
)

var docxNamespaceProfiles = []struct{ name, word, office string }{
	{"transitional", docxWordNamespace, testDOCXOfficeNS},
	{"strict", docxStrictNamespace, testDOCXStrictNS},
}

func docxTableXML(rows ...string) string { return `<w:tbl>` + strings.Join(rows, "") + `</w:tbl>` }

func docxRowXML(cells ...string) string { return `<w:tr>` + strings.Join(cells, "") + `</w:tr>` }

func docxCellXML(blocks ...string) string { return `<w:tc>` + strings.Join(blocks, "") + `</w:tc>` }

func docxTextCellXML(text string) string { return docxCellXML(docxtest.Paragraph(text)) }

func extractDOCXBody(t *testing.T, body string) (string, error) {
	t.Helper()
	return extractStoryFixture(t, "body", map[string]string{
		"word/document.xml": docxtest.Document(docxWordNamespace, testDOCXOfficeNS, body),
	})
}

func TestDOCXParagraphsAreSeparatedByBlankLines(t *testing.T) {
	paragraphs := []string{
		"Installation",
		"Run the installer and accept the defaults.",
		"Troubleshooting",
		"Restart the service if the port is busy.",
	}
	var body strings.Builder
	for _, paragraph := range paragraphs {
		body.WriteString(docxtest.Paragraph(paragraph))
	}
	for _, ns := range docxNamespaceProfiles {
		t.Run(ns.name, func(t *testing.T) {
			got, err := extractStoryFixture(t, "body", map[string]string{"word/document.xml": docxtest.Document(ns.word, ns.office, body.String())})
			require.NoError(t, err)
			require.Equal(t, strings.Join(paragraphs, "\n\n"), got)
			require.Equal(t, paragraphs, textutil.SplitParagraphs(textutil.NormalizeForIngest(got)))
		})
	}
}

func TestDOCXHeadingsAndListItemsAreParagraphs(t *testing.T) {
	heading := func(text string) string {
		return `<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>` + text + `</w:t></w:r></w:p>`
	}
	item := func(text string) string {
		return `<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>` + text + `</w:t></w:r></w:p>`
	}
	got, err := extractDOCXBody(t, heading("Network setup")+docxtest.Paragraph("Configure the proxy before the first start.")+
		item("Open the settings panel")+item("Select the network tab")+`<w:p/>`+heading("Verification")+docxtest.Paragraph("Send a test request."))
	require.NoError(t, err)
	require.Equal(t, []string{
		"Network setup",
		"Configure the proxy before the first start.",
		"Open the settings panel",
		"Select the network tab",
		"Verification",
		"Send a test request.",
	}, textutil.SplitParagraphs(textutil.NormalizeForIngest(got)))
}

func TestDOCXLineBreaksStayInsideParagraph(t *testing.T) {
	got, err := extractDOCXBody(t, `<w:p><w:r><w:t>Line one</w:t><w:br/><w:t>Line two</w:t><w:cr/><w:t>Line three</w:t>`+
		`<w:br w:type="page"/><w:t>Line four</w:t></w:r></w:p>`+docxtest.Paragraph("Next paragraph."))
	require.NoError(t, err)
	require.Equal(t, "Line one\nLine two\nLine three\nLine four\n\nNext paragraph.", got)
}

func TestDOCXTableRowsSeparateCellsWithTabs(t *testing.T) {
	got, err := extractDOCXBody(t, docxtest.Paragraph("The table lists the limits.")+
		docxTableXML(
			docxRowXML(docxTextCellXML("Name"), docxTextCellXML("Value")),
			docxRowXML(docxTextCellXML("Alice"), docxTextCellXML("42")),
			docxRowXML(docxTextCellXML("Bob"), docxTextCellXML("17")))+
		docxtest.Paragraph("Values are in seconds."))
	require.NoError(t, err)
	require.Equal(t, "The table lists the limits.\n\nName\tValue\n\nAlice\t42\n\nBob\t17\n\nValues are in seconds.", got)
}

func TestDOCXTableCellParagraphsStaySeparate(t *testing.T) {
	got, err := extractDOCXBody(t, docxTableXML(docxRowXML(
		docxCellXML(docxtest.Paragraph("Overview"),
			docxtest.Paragraph("The first paragraph explains the purpose of the form."),
			docxtest.Paragraph("The second paragraph lists who must sign it.")),
		docxTextCellXML("Side note: keep a copy.")))+
		docxtest.Paragraph("Closing paragraph after the layout table."))
	require.NoError(t, err)
	require.Equal(t, "Overview\n\nThe first paragraph explains the purpose of the form.\n\n"+
		"The second paragraph lists who must sign it.\tSide note: keep a copy.\n\nClosing paragraph after the layout table.", got)
}

func TestDOCXNestedTablesAndTextBoxesStartParagraphs(t *testing.T) {
	box := `<w:p><w:r><w:drawing><w:txbxContent>` + docxtest.Paragraph("Box one") + docxtest.Paragraph("Box two") +
		`</w:txbxContent></w:drawing><w:t>Cell text after box.</w:t></w:r></w:p>`
	for _, tt := range []struct{ name, body, want string }{
		{"nested table", docxTableXML(docxRowXML(
			docxCellXML(docxtest.Paragraph("Outer cell text."),
				docxTableXML(docxRowXML(docxTextCellXML("Inner A"), docxTextCellXML("Inner B")))),
			docxTextCellXML("Outer right."))),
			"Outer cell text.\n\nInner A\tInner B\n\nOuter right."},
		{"text box in a cell", docxTableXML(docxRowXML(docxCellXML(box), docxTextCellXML("Next cell"))),
			"Box one\n\nBox two\n\nCell text after box.\tNext cell"},
		{"text box in a later cell", docxTableXML(docxRowXML(docxTextCellXML("Cell one."), docxCellXML(
			`<w:p><w:r><w:drawing><w:txbxContent>`+docxtest.Paragraph("Box text.")+`</w:txbxContent></w:drawing><w:t>Cell two text.</w:t></w:r></w:p>`))),
			"Cell one.\n\nBox text.\n\nCell two text."},
		{"adjacent tables", docxTableXML(docxRowXML(docxTextCellXML("Table one"), docxTextCellXML("first"))) +
			docxTableXML(docxRowXML(docxTextCellXML("Table two"), docxTextCellXML("second"))),
			"Table one\tfirst\n\nTable two\tsecond"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractDOCXBody(t, tt.body)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDOCXDeletedAndEmptyCellsKeepRowSeparators(t *testing.T) {
	deletedCell := `<w:tc><w:tcPr><w:cellDel w:id="1" w:author="a"/></w:tcPr>` + docxtest.Paragraph("Beta") + `</w:tc>`
	deletedRow := `<w:tr><w:trPr><w:del w:id="2" w:author="a"/></w:trPr>` + docxTextCellXML("Removed") + docxTextCellXML("row") + `</w:tr>`
	got, err := extractDOCXBody(t, docxTableXML(
		docxRowXML(docxTextCellXML("Alpha"), deletedCell, docxCellXML(`<w:p/>`), docxTextCellXML("Gamma")),
		deletedRow,
		docxRowXML(docxTextCellXML("Delta"), docxTextCellXML("Epsilon"))))
	require.NoError(t, err)
	require.Equal(t, "Alpha\tGamma\n\nDelta\tEpsilon", got)
}

func TestDOCXDeletedParagraphMarkJoinsWithinCell(t *testing.T) {
	revised := `<w:p><w:pPr><w:rPr><w:del w:id="1" w:author="a"/></w:rPr></w:pPr><w:r><w:t xml:space="preserve">Joined </w:t></w:r></w:p>`
	got, err := extractDOCXBody(t, docxTableXML(docxRowXML(docxCellXML(revised, docxtest.Paragraph("text")), docxTextCellXML("Other"))))
	require.NoError(t, err)
	require.Equal(t, "Joined text\tOther", got)
}

func TestDOCXLabelsStayOnLineBeforeFirstParagraph(t *testing.T) {
	relationships := func(kind, target string) string {
		return docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, kind, "r", target))
	}
	row := docxTableXML(docxRowXML(docxTextCellXML("Title"), docxTextCellXML("Date")))
	header := map[string]string{
		"word/document.xml": docxtest.Document(docxWordNamespace, testDOCXOfficeNS,
			docxTableXML(docxRowXML(docxTextCellXML("Body left"), docxTextCellXML("Body right")))+`<w:sectPr><w:headerReference r:id="r"/></w:sectPr>`),
		"word/_rels/document.xml.rels": relationships("header", "header.xml"),
		"word/header.xml":              docxtest.Story(docxWordNamespace, "hdr", row+docxtest.Paragraph("Second header paragraph")),
	}
	comment := map[string]string{
		"word/document.xml":            docxtest.Document(docxWordNamespace, testDOCXOfficeNS, `<w:p><w:r><w:commentReference w:id="1"/></w:r></w:p>`),
		"word/_rels/document.xml.rels": relationships("comments", "comments.xml"),
		"word/comments.xml": docxtest.Story(docxWordNamespace, "comments", `<w:comment w:id="1">`+
			docxtest.Paragraph("First comment paragraph.")+docxtest.Paragraph("Second comment paragraph.")+`</w:comment>`),
	}
	for _, tt := range []struct {
		name, stories string
		parts         map[string]string
		want          string
	}{
		{"header", "headers", header, "[DOCX header]\nTitle\tDate\n\nSecond header paragraph"},
		{"header after a body row", "body,headers", header, "Body left\tBody right\n\n[DOCX header]\nTitle\tDate\n\nSecond header paragraph"},
		{"comment", "comments", comment, "[DOCX comment]\nFirst comment paragraph.\n\nSecond comment paragraph."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractStoryFixture(t, tt.stories, tt.parts)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDOCXReadableTextThresholdIsUnchanged(t *testing.T) {
	body := func(values ...string) string {
		var markup strings.Builder
		for _, value := range values {
			markup.WriteString(docxtest.Paragraph(value))
		}
		return markup.String()
	}
	got, err := extractDOCXBody(t, body("a", "b", "c", "d", "e"))
	require.ErrorIs(t, err, ErrNoText)
	require.Empty(t, got)
	got, err = extractDOCXBody(t, body("ab", "c", "d", "e", "f"))
	require.NoError(t, err)
	require.Equal(t, "ab\n\nc\n\nd\n\ne\n\nf", got)
}

func TestDOCXParagraphAndCellSeparatorsShareTextLimit(t *testing.T) {
	for _, tt := range []struct {
		name, separator string
		markup          func(first, second string) string
	}{
		{"paragraphs", "\n\n", func(first, second string) string {
			return docxtest.Paragraph(first) + docxtest.Paragraph(second)
		}},
		{"cells", "\t", func(first, second string) string {
			return docxTableXML(docxRowXML(docxTextCellXML(first), docxTextCellXML(second)))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			first := strings.Repeat("x", domain.MaxContentBytes-len(tt.separator)-1)
			got, err := extractDOCXBody(t, tt.markup(first, "y"))
			require.NoError(t, err)
			require.True(t, got == first+tt.separator+"y", "text at the limit differs")
			require.Len(t, got, domain.MaxContentBytes)
			got, err = extractDOCXBody(t, tt.markup(first, "yy"))
			require.ErrorIs(t, err, ErrContentTooLarge)
			require.Empty(t, got)
		})
	}
}
