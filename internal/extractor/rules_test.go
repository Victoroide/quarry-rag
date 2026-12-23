package extractor_test

import (
	"bytes"
	"encoding/binary"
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
// chunks differ from those recorded for the current number of its type.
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
		})},
		extractor.FileTypeDOC: {},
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
			outputs := make(map[string]string)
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
					outputs[name+"/by-page"] = strings.Join(texts, "\x00")
				}
			}
			rulestest.Check(t, ft, outputs)
		})
	}
}

func TestRulesVersionOfOtherTypesIsThatOfText(t *testing.T) {
	require.Equal(t, extractor.RulesVersion(extractor.FileTypeText), extractor.RulesVersion(""))
	for _, ft := range []extractor.FileType{extractor.FileTypeText, extractor.FileTypePDF, extractor.FileTypeDOCX, extractor.FileTypeDOC} {
		require.Positive(t, extractor.RulesVersion(ft), ft)
	}
}

func utf16File(text string) []byte {
	data := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(text)) {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	return data
}
