package extractor_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/testutil/rulestest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

// TestChangedTextNeedsANewRulesVersion fails when a fixture's stored text or
// chunks differ from those recorded for the current numbers of its type.
func TestChangedTextNeedsANewRulesVersion(t *testing.T) {
	docStories, err := extractor.ParseDOCStories("body,footnotes,endnotes,headers,footers,comments")
	require.NoError(t, err)
	docxStories, err := extractor.ParseDOCXStories("body,footnotes,endnotes,headers,footers,comments")
	require.NoError(t, err)

	files := map[extractor.FileType]map[string][]byte{
		extractor.FileTypeText: {"utf16": utf16File("Größe 10\u00a0cm und <b>fett</b>.\r\nZweite Zeile.")},
		extractor.FileTypePDF: {
			"pages":  testutil.PDFWithPageStreams("BT /F1 12 Tf 72 700 Td (Archive operating hours.) Tj 0 -14 Td (Open on Mon-) Tj 0 -14 Td (day at 10:00.) Tj ET", "BT /F1 12 Tf (Second page a <b and b> c) Tj ET"),
			"arrays": testutil.PDFWithPageStreams("BT /F1 12 Tf 72 700 Td [(Spa) -20 (ced) -400 (words)] TJ T* (Next line) Tj ET"),
		},
		extractor.FileTypeDOCX: {"structure": docxtest.Package(t, map[string]string{
			"_rels/.rels": docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "officeDocument", "r1", "word/document.xml")),
			"word/document.xml": docxtest.Document(wordprocessingml.Word, wordprocessingml.OfficeRelationships,
				`<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Gate list</w:t></w:r></w:p>`+
					`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>First item</w:t></w:r></w:p>`+
					`<w:p><w:r><w:t>10</w:t></w:r><w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:t>6</w:t></w:r><w:r><w:tab/><w:t>N</w:t><w:br/><w:t>next line</w:t></w:r></w:p>`+
					`<w:tbl><w:tr><w:tc>`+docxtest.Paragraph("North")+`</w:tc><w:tc>`+docxtest.Paragraph("06:00")+`</w:tc></w:tr><w:tr><w:tc>`+docxtest.Paragraph("South")+`</w:tc><w:tc>`+docxtest.Paragraph("07:30")+`</w:tc></w:tr></w:tbl>`),
		}), "sentences": docxtest.Package(t, map[string]string{
			"_rels/.rels":       docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "officeDocument", "r1", "word/document.xml")),
			"word/document.xml": docxtest.Document(wordprocessingml.Word, wordprocessingml.OfficeRelationships, docxtest.Paragraph(strings.Repeat("यह एक वाक्य है और इसमें कुछ और शब्द भी हैं। ", 8))),
		}), "equations": docxtest.Package(t, map[string]string{
			"_rels/.rels": docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "officeDocument", "r1", "word/document.xml")),
			"word/document.xml": strings.Replace(docxtest.Document(wordprocessingml.Word, wordprocessingml.OfficeRelationships,
				`<w:p><w:r><w:t xml:space="preserve">The mean is </w:t></w:r><m:oMath><m:f><m:num><m:r><m:t>1+2</m:t></m:r></m:num><m:den><m:r><m:t>3</m:t></m:r></m:den></m:f></m:oMath>`+
					`<w:r><w:t xml:space="preserve"> of </w:t></w:r><m:oMath><m:sSup><m:e><m:r><m:t>10</m:t></m:r></m:e><m:sup><m:r><m:t>6</m:t></m:r></m:sup></m:sSup></m:oMath></w:p>`+
					`<w:p><m:oMath><m:rad><m:deg/><m:e><m:r><m:t>x+1</m:t></m:r></m:e></m:rad><m:r><m:t>=</m:t></m:r><m:f><m:num><m:func><m:fName><m:r><m:t>sin</m:t></m:r></m:fName><m:e><m:r><m:t>x</m:t></m:r></m:e></m:func></m:num>`+
					`<m:den><m:r><m:t>2a</m:t></m:r></m:den></m:f><m:r><m:t>y</m:t></m:r><m:rad><m:deg><m:r><m:t>3</m:t></m:r></m:deg><m:e><m:r><m:t>27</m:t></m:r></m:e></m:rad></m:oMath></w:p>`), " ", ` xmlns:m="`+wordprocessingml.Math+`" `, 1),
		})},
		extractor.FileTypeDOC:  {},
		extractor.FileTypePPTX: {"deck": rulesDeck(t), "slides": rulesSlides(t)},
		extractor.FileTypeEML:  {"message": []byte(rulesMail)},
		extractor.FileTypeXLSX: {"book": rulesBook(t)},
		extractor.FileTypeODT:  {"letter": rulesLetter(t)},
		extractor.FileTypeODS:  {"book": rulesSheets(t)},
		extractor.FileTypeCSV: {
			"semicolons": []byte("Article;;Net price;Net price;\r\nA17;\"brass | \"\"DN 50\"\"\r\nlong\";16,50;19,64;\r\n;;;;\r\nA18;---;;;\r\n"),
			"wide":       []byte("sep=|\n" + strings.Repeat("Name of a column|", 80) + "last\n" + strings.Repeat("value|", 80) + strings.Repeat("a long cell ", 90)),
		},
	}
	testdata := os.DirFS("testdata")
	for ft, pattern := range map[extractor.FileType][]string{
		extractor.FileTypeText: {"rules/*"},
		extractor.FileTypeDOCX: {"*.docx"},
		extractor.FileTypeDOC:  {"*.doc", "poi/*.doc"},
	} {
		for _, glob := range pattern {
			paths, globErr := fs.Glob(testdata, glob)
			require.NoError(t, globErr)
			require.NotEmpty(t, paths, glob)
			for _, name := range paths {
				data, readErr := fs.ReadFile(testdata, name)
				require.NoError(t, readErr)
				files[ft][path.Base(name)] = data
			}
		}
	}
	for ft, named := range files {
		t.Run(string(ft), func(t *testing.T) {
			outputs := make(map[string]rulestest.Result)
			for name, data := range named {
				text, extractErr := extractor.New(ft).Extract(t.Context(), bytes.NewReader(data))
				require.NoError(t, extractErr, name)
				outputs[name] = rulestest.Output(t, ft, text, nil)
				switch ft {
				case extractor.FileTypeDOC, extractor.FileTypeDOCX:
					text, extractErr = extractor.NewWithStories(ft, docStories, docxStories).Extract(t.Context(), bytes.NewReader(data))
					require.NoError(t, extractErr, name)
					outputs[name+"/all-stories"] = rulestest.Output(t, ft, text, nil)
				case extractor.FileTypePDF:
					pages, pagesErr := extractor.ExtractPDFPages(t.Context(), bytes.NewReader(data))
					require.NoError(t, pagesErr, name)
					var texts []string
					for _, page := range pages {
						texts = append(texts, string(page.Evidence)+"\x00"+page.Text)
					}
					outputs[name+"/by-page"] = rulestest.Result{Text: strings.Join(texts, "\x00")}
				}
			}
			rulestest.Check(t, ft, outputs)
		})
	}
}

// rulesBook has titles, names in two rows, merged cells, several tables and a long row.
const rulesMail = "Subject: =?utf-8?Q?Preise_f=C3=BCr_M=C3=A4rz?=\nFrom: Jane <jane@example.org>\nTo: a@example.org\nDate: Tue, 3 Mar 2026 10:22:33 +0100\n" +
	"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain; charset=utf-8\n\nUse <b> and <div>.\n> The old price\n>> was 5.\n" +
	"--b\nContent-Type: text/html; charset=utf-8\n\n<p>A page shows &lt;b&gt;<br>in bold.</p>\n--b\nContent-Type: application/pdf; name=list.pdf\n\nx\n--b--\n"

func rulesBook(t *testing.T) []byte {
	return testutil.XLSXBook{
		Names: []string{"Info", "Schools"}, States: []string{"visible", "visible", "hidden"},
		Sheets: []string{
			testutil.XLSXRows([]string{"About this file"}, []string{"", "Open data"}),
			testutil.XLSXRows([]string{"Schools by district"}, nil, []string{"District", "Schools", "", "Note"}, []string{"", "Classes", "Pupils", ""},
				[]string{"North", "#12", "#271", strings.Repeat("a long note on this district ", 30)}, []string{"", "#16.499999999999996", "#8", "a | b"}, nil,
				[]string{"Table 2"}, []string{"Day", "Share"}, []string{"#45352", "#0.125"}) + testutil.XLSXMerged("A3:A4", "B3:C3", "D3:D4", "A5:A6"),
			testutil.XLSXRows([]string{"Old"}),
		},
	}.Data(t)
}

// rulesDeck has every kind of content that the reader of presentations writes.
func rulesDeck(t *testing.T) []byte {
	cell := func(text string) string {
		return `<a:tc><a:txBody>` + testutil.PPTXParagraph(text) + `</a:txBody></a:tc>`
	}
	parts := testutil.PPTXDeck(
		testutil.PPTXBox("Hidden cover"),
		testutil.PPTXBox("Before the title")+testutil.PPTXTitle("Opening hours")+
			`<p:graphicFrame><a:graphic><a:graphicData><a:tbl><a:tr>`+cell("North")+cell("06:00")+`</a:tr><a:tr>`+cell("South")+cell("07:30")+`</a:tr></a:tbl></a:graphicData></a:graphic></p:graphicFrame>`+
			testutil.PPTXShape(`type="ftr"`, testutil.PPTXParagraph("Footer")),
		"",
		testutil.PPTXShape("", `<a:p><a:pPr><a:buAutoNum type="arabicPeriod"/></a:pPr><a:r><a:t>up to 10</a:t></a:r><a:r><a:rPr baseline="30000"/><a:t>6</a:t></a:r><a:br/><a:r><a:t>cells</a:t></a:r></a:p>`+
			`<a:p><a:pPr><a:buAutoNum type="arabicPeriod"/></a:pPr><a:r><a:t>the mean </a:t></a:r><a14:m><m:oMath><m:f><m:num><m:r><m:t>a+1</m:t></m:r></m:num><m:den><m:r><m:t>2</m:t></m:r></m:den></m:f></m:oMath></a14:m></a:p>`),
		`<p:graphicFrame><a:graphic><a:graphicData><c:chart xmlns:c="`+wordprocessingml.Chart+`" r:id="c1"/></a:graphicData></a:graphic></p:graphicFrame>`+
			`<p:graphicFrame><a:graphic><a:graphicData><dgm:relIds xmlns:dgm="`+wordprocessingml.Diagram+`" r:dm="d1"/></a:graphicData></a:graphic></p:graphicFrame>`+testutil.PPTXTitle("Sales"),
	)
	office := wordprocessingml.OfficeRelationships
	parts[testutil.PPTXSlideRelationshipsName(5)] = docxtest.Relationships(
		docxtest.Relationship(office, "chart", "c1", "../charts/chart1.xml"), docxtest.Relationship(office, "diagramData", "d1", "../diagrams/data1.xml"))
	parts["ppt/charts/chart1.xml"] = `<c:chartSpace xmlns:c="` + wordprocessingml.Chart + `"><c:ser><c:tx><c:v>Share</c:v></c:tx><c:cat><c:strRef><c:strCache><c:pt idx="0"><c:v>North</c:v></c:pt><c:pt idx="1"><c:v>South</c:v></c:pt></c:strCache></c:strRef></c:cat>` +
		`<c:val><c:numRef><c:numCache><c:formatCode>0%</c:formatCode><c:pt idx="0"><c:v>0.28999999999999998</c:v></c:pt><c:pt idx="1"><c:v>0.71</c:v></c:pt></c:numCache></c:numRef></c:val></c:ser></c:chartSpace>`
	parts["ppt/diagrams/data1.xml"] = `<dgm:dataModel xmlns:dgm="` + wordprocessingml.Diagram + `" xmlns:a="` + wordprocessingml.Drawing + `"><dgm:ptLst><dgm:pt><dgm:t>` +
		testutil.PPTXParagraph("Plan") + `</dgm:t></dgm:pt><dgm:pt><dgm:t>` + testutil.PPTXParagraph("Build") + `</dgm:t></dgm:pt></dgm:ptLst></dgm:dataModel>`
	testutil.HidePPTXSlide(parts, 1)
	testutil.AddPPTXNotes(parts, 2, "Say that the gates open earlier in summer.")
	return docxtest.Package(t, parts)
}

// rulesSlides has more text than fits into the chunk of a group of slides.
func rulesSlides(t *testing.T) []byte {
	trees := make([]string, 0, 12)
	for number := range 12 {
		trees = append(trees, testutil.PPTXTitle(fmt.Sprintf("Gate %d", number+1))+
			testutil.PPTXBox(strings.Repeat(fmt.Sprintf("The gate %d opens at six and closes at nine. ", number+1), 1+number%4)))
	}
	return testutil.PPTXPackage(t, trees...)
}

func TestRulesVersionOfOtherTypesIsThatOfText(t *testing.T) {
	require.Equal(t, extractor.RulesVersion(extractor.FileTypeText), extractor.RulesVersion(""))
	for _, ft := range []extractor.FileType{extractor.FileTypeText, extractor.FileTypePDF, extractor.FileTypeDOCX, extractor.FileTypeDOC, extractor.FileTypePPTX, extractor.FileTypeCSV, extractor.FileTypeEML, extractor.FileTypeODT, extractor.FileTypeODS, extractor.FileTypePNG, extractor.FileTypeJPEG, extractor.FileTypeTIFF} {
		rules := extractor.CurrentRules(ft)
		require.Equal(t, rules.Version, extractor.RulesVersion(ft), ft)
		require.Positive(t, rules.Text, ft)
		require.LessOrEqual(t, rules.Text, rules.Version, "%s: a new text is also a new version", ft)
	}
}

// A release before pictures cuts the recognized text of one as plain text and stores the number of text.
func TestAPictureCutAsPlainTextIsOutdated(t *testing.T) {
	const textBeforePictures = 3
	for _, ft := range []extractor.FileType{extractor.FileTypePNG, extractor.FileTypeJPEG, extractor.FileTypeTIFF} {
		rules := extractor.CurrentRules(ft)
		require.Greater(t, rules.Version, textBeforePictures, ft)
		require.LessOrEqual(t, rules.Text, textBeforePictures, "%s: the recognized text is the same, so a new cut is enough", ft)
	}
}

func TestSentTextNeverNeedsANewUpload(t *testing.T) {
	require.Equal(t, 1, extractor.CurrentRules("").Text, "no rule reads a text that is sent without a file")
}

func utf16File(text string) []byte {
	data := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(text)) {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	return data
}

// Tables and messages were stored as plain text once. Such a file counts as one of the rules of today.
// A text with the name of a file of OpenDocument was never one: that format could not be stored.
func TestStoredTextWithTheNameOfATableOrMessage(t *testing.T) {
	for name, want := range map[string]extractor.FileType{"prices.csv": extractor.FileTypeCSV, "a.b.TSV": extractor.FileTypeCSV, "Note.EML": extractor.FileTypeEML, "letter.ODT": extractor.FileTypeText, "Sheet.ods": extractor.FileTypeText, "csv": extractor.FileTypeText, "a.txt": extractor.FileTypeText, "": extractor.FileTypeText} {
		require.Equal(t, want, extractor.ReadAs(extractor.FileTypeText, name), name)
	}
	require.Equal(t, extractor.FileTypePDF, extractor.ReadAs(extractor.FileTypePDF, "a.csv"))
	for _, ft := range []extractor.FileType{extractor.FileTypeCSV, extractor.FileTypeEML} {
		require.Greater(t, extractor.CurrentRules(ft).Text, extractor.CurrentRules(extractor.FileTypeText).Version, "a new cut of the plain text does not make it a file of type %s", ft)
	}
}
