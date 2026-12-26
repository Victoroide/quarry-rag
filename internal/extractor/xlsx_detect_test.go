package extractor

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

func priceBook() testutil.XLSXBook {
	return testutil.XLSXBook{
		Names: []string{"Prices", "Old prices"}, States: []string{"visible", "hidden"},
		Sheets: []string{testutil.XLSXRows([]string{"Article", "Price"}, []string{"A17", "#5"}), testutil.XLSXRows([]string{"Article", "Price"}, []string{"A17", "#4"})},
	}
}

func TestResolveWorkbooks(t *testing.T) {
	book := priceBook().Data(t)
	strict := priceBook()
	strict.Strict = true
	for _, tt := range []struct {
		name string
		data []byte
		want FileType
		err  error
	}{
		{"book.xlsx", book, FileTypeXLSX, nil},
		{"book.XLSX", book, FileTypeXLSX, nil},
		{"book", book, FileTypeXLSX, nil},
		{"strict.xlsx", strict.Data(t), FileTypeXLSX, nil},
		{"renamed.xlsx", officePackage(t, `<workbook xmlns="`+wordprocessingml.Spreadsheet+`"/>`), FileTypeXLSX, nil},
		{"book.docx", book, "", ErrTypeMismatch},
		{"book.csv", book, "", ErrTypeMismatch},
		{"book.xlsm", book, "", ErrUnsupportedType},
		{"book.xltx", book, "", ErrUnsupportedType},
		{"book.xlsb", officePackage(t, "\x83\x01\x00"), "", ErrUnsupportedType},
		{"deck.xlsx", testutil.PPTXPackage(t, testutil.PPTXBox("First slide")), "", ErrTypeMismatch},
		{"table.xlsx", []byte("Article;Price\nA17;5\n"), "", ErrTypeMismatch},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Resolve(tt.name, tt.data)
			require.Equal(t, tt.want, got)
			require.ErrorIs(t, err, tt.err)
		})
	}
}

// The separate process passes on the count of hidden parts and the reason of a refusal.
func TestSandboxReadsWorkbooks(t *testing.T) {
	data := priceBook().Data(t)
	ft, ctx, err := ResolveForExtraction(t.Context(), "book.xlsx", data)
	require.NoError(t, err)
	require.Equal(t, FileTypeXLSX, ft)
	require.Positive(t, docxDetectionWork(ctx))
	sandbox, err := NewSandbox(SandboxConfig{})
	require.NoError(t, err)
	text, hidden, err := sandbox.ExtractSheets(ctx, FileTypeXLSX, data)
	require.NoError(t, err)
	require.Equal(t, "\"\fPrices\"\nArticle\tPrice\nA17\t5", text)
	require.Equal(t, domain.HiddenParts{Sheets: 1}, hidden)

	broken := testutil.XLSXBook{Sheets: []string{`<sheetData><row r="3"><c r="A3"><f>1+1</f></c></row></sheetData>`}}
	_, _, err = sandbox.ExtractSheets(t.Context(), FileTypeXLSX, broken.Data(t))
	var refused *TableError
	require.ErrorAs(t, err, &refused)
	require.True(t, strings.HasPrefix(refused.Error(), "sheet 1, near row 3, has a formula without its result"), refused.Error())

	_, _, err = sandbox.ExtractSheets(t.Context(), FileTypeXLSX, testutil.XLSXBook{Sheets: []string{""}}.Data(t))
	require.ErrorContains(t, err, ErrNoText.Error())
}
