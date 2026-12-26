package extractor

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

func sheetPart(t *testing.T, data []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	part, err := fs.ReadFile(zr, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(part)
}

func TestWorkbookFileIsReadAgain(t *testing.T) {
	prices := [][]string{{"Town", "2023", "Price"}, {"Aach", "1.5", "=1+1"}, {"Bonn", "", " two\nlines <&> _x0041_"}}
	days := [][]string{{"Name", "Day"}, {"Ada", "2024-03-01"}}
	for _, tt := range []struct {
		name   string
		tables []domain.SheetTable
		sheets int
	}{
		{"titles and a table", []domain.SheetTable{{Name: `Prices <"&'>`, Titles: []string{"Spring | 2024", "in EUR"}, Rows: prices}}, 1},
		{"later tables of a sheet", []domain.SheetTable{{Name: "S", Rows: prices}, {Name: "S (2)", Titles: []string{"Later"}, Rows: prices}, {Name: "S (3)", Rows: prices}, {Name: "T", Rows: prices}}, 2},
		{"a table with years as names", []domain.SheetTable{{Name: "S", Rows: prices}, {Name: "S (2)", Rows: [][]string{{"Region", "2022", "2023"}, {"North", "7", "8"}}}}, 1},
		{"a sheet with the name of a later table", []domain.SheetTable{{Name: "S", Rows: prices}, {Name: "S (3)", Rows: prices}, {Name: "S (2)", Rows: prices}}, 2},
		{"later tables without a number", []domain.SheetTable{{Name: "S", Rows: prices}, {Name: "S (2)", Rows: prices}, {Name: "T", Rows: days}, {Name: "T (2)", Titles: []string{"Later"}, Rows: days}}, 3},
		{"names of sheets like escapes", []domain.SheetTable{{Name: "tax_x", Rows: prices}, {Name: "a_x0041_", Rows: prices}}, 2},
		{"lines alone", []domain.SheetTable{{Name: "About", Titles: []string{"one", "two", "three"}}, {Name: "S", Rows: prices}}, 2},
		{"one column", []domain.SheetTable{{Name: "S", Rows: [][]string{{"Town"}, {"Aach"}, {"7"}}}}, 1},
		{"a long name of a sheet", []domain.SheetTable{{Name: strings.Repeat("long/", 20), Rows: prices}}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := domain.FormatSheets(tt.tables)
			data, err := WorkbookFile(t.Context(), text)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(data)); err != nil || got != text {
				t.Errorf("read again as %q, %v, want %q", got, err, text)
			}
			if got := strings.Count(sheetPart(t, data, "xl/workbook.xml"), "<sheet "); got != tt.sheets {
				t.Errorf("%d sheets, want %d", got, tt.sheets)
			}
			if again, err := WorkbookFile(t.Context(), text); err != nil || !bytes.Equal(again, data) {
				t.Errorf("another file for the same text, %v", err)
			}
		})
	}
}

// A cell is a number only if a sheet shows the same characters and gives them back.
func TestWorkbookFileNumbers(t *testing.T) {
	for _, tt := range []struct {
		text, style string // The style is empty for a text.
	}{
		{"0", "1"}, {"42", "1"}, {"-7", "1"}, {"1.5", "2"}, {"-0.25", "3"}, {"123456789012345", "1"}, {"0.00000000000012", ""}, {"0.0000001", "8"},
		{"1234567890123456", ""}, {"0.12345678901234", "15"}, {"0.123456789012345", ""}, {"007", ""}, {"1.50", ""}, {"-0", ""}, {"+5", ""}, {".5", ""}, {"5.", ""}, {"1e3", ""}, {"1E+300", ""},
		{"1,5", ""}, {"1.2.3", ""}, {"--1", ""}, {"-", ""}, {"12%", ""}, {"2024-03-01", ""}, {"TRUE", ""}, {"#N/A", ""}, {"0x10", ""}, {"=1+1", ""}, {"NaN", ""},
	} {
		data, err := WorkbookFile(t.Context(), domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"1", "b"}, {"a", tt.text}}}}))
		if err != nil {
			t.Errorf("%q: %v", tt.text, err)
			continue
		}
		sheet := sheetPart(t, data, "xl/worksheets/sheet1.xml")
		want := `<c r="B2" t="inlineStr"><is><t xml:space="preserve">` + tt.text + `</t></is></c>`
		if tt.style != "" {
			want = `<c r="B2" s="` + tt.style + `"><v>` + tt.text + `</v></c>`
		}
		if !strings.Contains(sheet, want) || strings.Contains(sheet, "<f") {
			t.Errorf("%q is written as %s", tt.text, sheet)
		}
		if !strings.Contains(sheet, `<c r="A1" t="inlineStr">`) {
			t.Errorf("a name of a column is no text: %s", sheet)
		}
	}
}

// The general format would round what it shows.
func TestWorkbookFileShowsAllDecimals(t *testing.T) {
	data, err := WorkbookFile(t.Context(), domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"a"}, {"0.12345678901234"}}}}))
	if err != nil {
		t.Fatal(err)
	}
	styles := sheetPart(t, data, "xl/styles.xml")
	for _, want := range []string{`numFmtId="164" formatCode="0"/>`, `numFmtId="166" formatCode="0.00"/>`, `numFmtId="178" formatCode="0.00000000000000"/>`} {
		if !strings.Contains(styles, want) {
			t.Errorf("the styles have no %s: %s", want, styles)
		}
	}
}

// Only what a program would decode is escaped, because some programs show the escape itself.
func TestWorkbookFileEscapes(t *testing.T) {
	for text, want := range map[string]string{
		"max_x": "max_x", "a_x1_xyz": "a_x1_xyz", "_x12G4_": "_x12G4_", "<_x>": "&lt;_x&gt;", "_x000D_": "_x005F_x000D_", "_x00e9_x0042_": "_x005F_x00e9_x005F_x0042_", "__x005F_x": "__x005F_x005F_x",
	} {
		if got := cellXML(text); got != want {
			t.Errorf("%q is written as %q, want %q", text, got, want)
		}
		if got := decodeCellEscapes(strings.NewReplacer("&lt;", "<", "&gt;", ">").Replace(want)); got != text {
			t.Errorf("%q is read as %q, want %q", want, got, text)
		}
	}
}

func TestWorkbookFileSaysWhyThereIsNone(t *testing.T) {
	for _, tt := range []struct{ name, text, want string }{
		{"no workbook", "a\tb\nc\td", "not that of a workbook"},
		{"too long", strings.Repeat("a", domain.MaxContentBytes+1), "exceeds"},
		{"a long cell", domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"a", "b"}, {"c", strings.Repeat("ä", maxCellUnits+1)}}}}), "more than 32767 characters"},
		{"a column without a name", domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"a", "b"}, {"c", "1"}}}, {Name: "T", Rows: [][]string{{"", "b"}, {"c", "1"}}}}), "table 2 of 2 would not be read again"},
		{"too many columns", domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{make([]string, maxSheetColumns+1), append(make([]string, maxSheetColumns), "x")}}}), "could not be read again"},
	} {
		if _, err := WorkbookFile(t.Context(), tt.text); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", tt.name, err, tt.want)
		}
	}
}
