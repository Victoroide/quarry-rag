package extractor

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

// officePackage has a main part of its own name with the given content.
func officePackage(t *testing.T, main string) []byte {
	t.Helper()
	return docxtest.Package(t, map[string]string{
		"_rels/.rels":     docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "officeDocument", "r1", "custom/main.xml")),
		"custom/main.xml": main,
	})
}

func TestResolvePresentations(t *testing.T) {
	deck := testutil.PPTXPackage(t, testutil.PPTXBox("First slide"))
	word := docxtest.Document(wordprocessingml.Word, wordprocessingml.OfficeRelationships, docxtest.Paragraph("Report"))
	utf16Deck := testutil.PPTXDeck(testutil.PPTXBox("First slide"))
	main := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(utf16Deck[testutil.PPTXMain])) {
		main = binary.LittleEndian.AppendUint16(main, unit)
	}
	utf16Deck[testutil.PPTXMain] = string(main)
	conventional := docxtest.Package(t, map[string]string{"word/document.xml": word})
	workbook := officePackage(t, `<workbook xmlns="urn:spreadsheet"/>`)
	for _, tt := range []struct {
		name string
		data []byte
		want FileType
		err  error
	}{
		{"deck.pptx", deck, FileTypePPTX, nil},
		{"deck.PPTX", deck, FileTypePPTX, nil},
		{"deck", deck, FileTypePPTX, nil},
		{"utf16.pptx", docxtest.Package(t, utf16Deck), FileTypePPTX, nil},
		{"deck.docx", deck, "", ErrTypeMismatch},
		{"deck.txt", deck, "", ErrTypeMismatch},
		{"deck.pptm", deck, "", ErrUnsupportedType},
		{"deck.ppsx", deck, "", ErrUnsupportedType},
		{"deck.potx", deck, "", ErrUnsupportedType},
		{"report.pptx", conventional, "", ErrTypeMismatch},
		{"renamed.pptx", officePackage(t, word), "", ErrTypeMismatch},
		{"renamed.docx", officePackage(t, word), FileTypeDOCX, nil},
		{"text.pptx", []byte("plain text"), "", ErrTypeMismatch},
		{"book.xlsx", workbook, "", ErrUnsupportedType},
		{"book.docx", workbook, "", ErrUnsupportedType},
		{"other.pptx", officePackage(t, `<presentation xmlns="urn:other"/>`), "", ErrUnsupportedType},
		// The Word reader reports what is wrong with a main part that has no readable root.
		{"broken.docx", officePackage(t, "no xml"), FileTypeDOCX, nil},
		{"broken.docx", officePackage(t, "<a:document/>"), FileTypeDOCX, nil},
		{"broken.docx", officePackage(t, "<!--"+strings.Repeat("x", maxPPTXRootBytes)+"-->"+word), FileTypeDOCX, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Resolve(tt.name, tt.data)
			require.Equal(t, tt.want, got)
			if tt.err == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.err)
			}
		})
	}
}

func TestSandboxReadsPresentations(t *testing.T) {
	data := testutil.PPTXPackage(t, testutil.PPTXBox("First slide"), testutil.PPTXBox("Second slide"))
	ft, ctx, err := ResolveForExtraction(t.Context(), "deck.pptx", data)
	require.NoError(t, err)
	require.Positive(t, docxDetectionWork(ctx))
	docStories, err := ParseDOCStories("comments")
	require.NoError(t, err)
	sandbox, err := NewSandbox(SandboxConfig{DOCXStories: docxComments, DOCStories: docStories}) // For Word files only.
	require.NoError(t, err)
	text, err := sandbox.Extract(ctx, ft, data)
	require.NoError(t, err)
	require.Equal(t, "First slide\n\n\fSecond slide", text)
	_, err = sandbox.Extract(t.Context(), ft, testutil.PPTXPackage(t, ""))
	require.ErrorContains(t, err, ErrNoText.Error())
}
