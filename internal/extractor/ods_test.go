package extractor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// ods returns a workbook with the given tables.
func ods(t testing.TB, automatic, tables string) []byte {
	t.Helper()
	return odfFile{mimetype: odfSpreadsheetMimetype, content: odfContent(automatic, `<office:spreadsheet>`+tables+`</office:spreadsheet>`)}.data(t)
}

func TestEncryptedWorkbookIsRefused(t *testing.T) {
	file := odfFile{mimetype: odfSpreadsheetMimetype, content: odfContent("", `<office:spreadsheet/>`), manifest: odfEncryptedManifest}
	if _, _, err := readODS(t, file.data(t)); !errors.Is(err, ErrEncryptedDocument) {
		t.Fatalf("err = %v, want ErrEncryptedDocument", err)
	}
}

func TestWorkbookOfAnotherTypeIsRefused(t *testing.T) {
	if _, _, err := readODS(t, odt(t, "", "", `<text:p>hello</text:p>`)); err == nil {
		t.Fatal("a text was read as a workbook")
	}
}

// odfCellXML writes a cell. A text that starts with # is a number, "~" is a cell that a merged
// area covers, and "" is an empty cell. A text that starts with {c,r} spans columns and rows.
func odfCellXML(cell string) string {
	switch {
	case cell == "":
		return `<table:table-cell/>`
	case cell == "~":
		return `<table:covered-table-cell/>`
	case strings.HasPrefix(cell, "{"):
		var cols, rows int
		end := strings.Index(cell, "}")
		_, _ = fmt.Sscanf(cell[1:end], "%d,%d", &cols, &rows)
		return fmt.Sprintf(`<table:table-cell table:number-columns-spanned="%d" table:number-rows-spanned="%d" office:value-type="string"><text:p>%s</text:p></table:table-cell>`, cols, rows, cell[end+1:])
	case strings.HasPrefix(cell, "#"):
		return `<table:table-cell office:value-type="float" office:value="` + cell[1:] + `"><text:p>` + cell[1:] + `</text:p></table:table-cell>`
	}
	return `<table:table-cell office:value-type="string"><text:p>` + cell + `</text:p></table:table-cell>`
}

// odsRows writes the rows of a sheet from its first cell. A nil row is a row without cells.
func odsRows(rows ...[]string) string {
	var b strings.Builder
	for _, cells := range rows {
		b.WriteString(`<table:table-row>`)
		for _, cell := range cells {
			b.WriteString(odfCellXML(cell))
		}
		if len(cells) == 0 {
			b.WriteString(`<table:table-cell/>`)
		}
		b.WriteString(`</table:table-row>`)
	}
	return b.String()
}

func odsSheet(name, rows string) string {
	return `<table:table table:name="` + name + `">` + rows + `</table:table>`
}

func readODS(t testing.TB, data []byte) (string, domain.HiddenParts, error) {
	t.Helper()
	return ExtractODS(context.Background(), bytes.NewReader(data))
}

// TestODSGivesTheTablesOfTheSameExcelWorkbook checks that a workbook has the same tables
// in both formats: the cases are those of the Excel reader for names of columns, merged areas
// and several tables on a sheet.
func TestODSGivesTheTablesOfTheSameExcelWorkbook(t *testing.T) {
	tests := []struct {
		name      string
		rows      [][]string
		xlsxRows  string
		xlsxMerge string
	}{
		{"names and numbers", [][]string{{"Name", "Count"}, {"Alpha", "#1"}, {"Beta", "#22"}}, testutil.XLSXRows([]string{"Name", "Count"}, []string{"Alpha", "#1"}, []string{"Beta", "#22"}), ""},
		{"a title and two tables", [][]string{{"Title"}, {"Year", "Firms"}, {"#2013", "#5"}, nil, {"Table 2"}, {"Type", "Staff"}, {"Broker", "#7"}},
			testutil.XLSXRows([]string{"Title"}, []string{"Year", "Firms"}, []string{"#2013", "#5"}, nil, []string{"Table 2"}, []string{"Type", "Staff"}, []string{"Broker", "#7"}), ""},
		{"merged names", [][]string{{"{2,1}Group", "~", "Name"}, {"a", "b", "c"}, {"x", "#1", "#2"}},
			testutil.XLSXRows([]string{"Group", "", "Name"}, []string{"a", "b", "c"}, []string{"x", "#1", "#2"}), testutil.XLSXMerged("A1:B1")},
		{"a merged area over rows", [][]string{{"Region", "Town"}, {"{1,2}North", "Aach"}, {"~", "Bonn"}},
			testutil.XLSXRows([]string{"Region", "Town"}, []string{"North", "Aach"}, []string{"", "Bonn"}), testutil.XLSXMerged("A2:A3")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want, err := New(FileTypeXLSX).Extract(context.Background(), bytes.NewReader(testutil.XLSXBook{Sheets: []string{tt.xlsxRows + tt.xlsxMerge}}.Data(t)))
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := readODS(t, ods(t, "", odsSheet("S1", odsRows(tt.rows...))))
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("ods:\n%s\nxlsx:\n%s", got, want)
			}
		})
	}
}

func TestODSValuesAndShownText(t *testing.T) {
	rows := `<table:table-row><table:table-cell office:value-type="string"><text:p>Item</text:p></table:table-cell><table:table-cell office:value-type="string"><text:p>Price</text:p></table:table-cell><table:table-cell office:value-type="string"><text:p>Date</text:p></table:table-cell></table:table-row>` +
		`<table:table-row><table:table-cell office:value-type="string"><text:p>Tea</text:p><text:p>second line</text:p></table:table-cell><table:table-cell office:value-type="currency" office:currency="EUR" office:value="1234.5"><text:p>1.234,50 €</text:p></table:table-cell><table:table-cell office:value-type="date" office:date-value="2024-03-01"><text:p>01.03.2024</text:p></table:table-cell></table:table-row>` +
		`<table:table-row><table:table-cell office:value-type="string" office:string-value="From attribute"/><table:table-cell office:value-type="percentage" office:value="0.25"/><table:table-cell office:value-type="boolean" office:boolean-value="true"/></table:table-row>` +
		`<table:table-row><table:table-cell office:value-type="string"><text:p>Result without a text<text:span text:style-name="Hide">HIDDEN</text:span></text:p></table:table-cell><table:table-cell office:value-type="float" office:value="5"><text:p/></table:table-cell><table:table-cell office:value-type="date" office:date-value="2024&#13;"/></table:table-row>` +
		`<table:table-row><table:table-cell office:value-type="string"><text:p>Err</text:p></table:table-cell><table:table-cell office:value-type="string" calcext:value-type="error"><text:p>#DIV/0!</text:p></table:table-cell><table:table-cell><text:p>a<text:s text:c="3"/>b<text:tab/>c<text:line-break/>d<office:annotation><text:p>comment</text:p></office:annotation></text:p></table:table-cell></table:table-row>`
	text, _, err := readODS(t, ods(t, `<style:style style:name="Hide" style:family="text"><style:text-properties text:display="none"/></style:style>`, odsSheet("Prices", rows)))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := domain.ParseSheets(text)
	if err != nil || len(tables) != 1 {
		t.Fatalf("tables = %v, err = %v", tables, err)
	}
	want := [][]string{
		{"Item", "Price", "Date"},
		{"Tea\nsecond line", "1234.5", "2024-03-01"},
		{"From attribute", "25%", "TRUE"},
		{"Result without a text", "5", "2024"},
		{"Err", "#DIV/0!", "a   b\tc\nd"},
	}
	if fmt.Sprint(tables[0].Rows) != fmt.Sprint(want) {
		t.Errorf("rows = %q\nwant   %q", tables[0].Rows, want)
	}
}

func TestODSHiddenParts(t *testing.T) {
	automatic := `<style:style style:name="ta1" style:family="table"><style:table-properties table:display="true"/></style:style>` +
		`<style:style style:name="ta2" style:family="table"><style:table-properties table:display="false"/></style:style>` +
		`<style:style style:name="co1" style:family="table-column"><style:table-column-properties style:column-width="0cm"/></style:style>` +
		`<style:style style:name="co2" style:family="table-column"><style:table-column-properties style:column-width="2.5cm"/></style:style>` +
		`<style:style style:name="ro1" style:family="table-row"><style:table-row-properties style:row-height="0cm"/></style:style>`
	row := func(a, b, c string, attr string) string {
		return `<table:table-row ` + attr + `>` + odfCellXML(a) + odfCellXML(b) + odfCellXML(c) + `</table:table-row>`
	}
	shown := odsSheet("Shown", `<table:table-column table:style-name="co2"/><table:table-column table:style-name="co1" table:number-columns-repeated="1"/><table:table-column/>`+
		row("Name", "Hidden column", "Count", "")+
		row("a", "b", "#1", `table:visibility="collapse"`)+
		row("c", "d", "#2", `table:style-name="ro1"`)+
		row("e", "f", "#3", `table:visibility="filter"`)+
		row("g", "h", "#4", `table:visibility="visible"`))
	hiddenSheet := `<table:table table:name="Secret" table:style-name="ta2">` + odsRows([]string{"Never", "Read"}, []string{"x", "#1"}) + `</table:table>`
	visibleSheet := `<table:table table:name="Open" table:style-name="ta1">` + odsRows([]string{"Seen", "Count"}, []string{"y", "#2"}) + `</table:table>`
	// The last values of another file are no hidden sheet.
	cache := `<table:table table:name="'file:///other.ods'#$S" table:style-name="ta_extref">` + odsRows([]string{"Never", "#1"}) + `</table:table>`
	text, hidden, err := readODS(t, ods(t, automatic, shown+hiddenSheet+visibleSheet+cache))
	if err != nil {
		t.Fatal(err)
	}
	if want := (domain.HiddenParts{Sheets: 1, Rows: 3, Columns: 1}); hidden != want {
		t.Errorf("hidden = %+v, want %+v", hidden, want)
	}
	for _, read := range []string{"Hidden column", "Shown", "Seen", "a", "c", "e", "g"} {
		if !strings.Contains(text, read) {
			t.Errorf("%q is hidden but is read: the text is\n%s", read, text)
		}
	}
	if strings.Contains(text, "Never") || strings.Contains(text, "Secret") {
		t.Errorf("a hidden sheet is read:\n%s", text)
	}
}

func TestODSSheetNames(t *testing.T) {
	book := odsSheet("One", odsRows([]string{"A", "B"}, []string{"x", "#1"})) + odsSheet("One", odsRows([]string{"A", "B"}, []string{"y", "#2"}))
	if _, _, err := readODS(t, ods(t, "", book)); err == nil || !strings.Contains(err.Error(), "rename it") {
		t.Errorf("a sheet with the name of another: err = %v", err)
	}
	long := odsSheet(strings.Repeat("n", maxSheetNameBytes+1), odsRows([]string{"A", "B"}))
	if _, _, err := readODS(t, ods(t, "", long)); err == nil || !strings.Contains(err.Error(), "name of sheet 1") {
		t.Errorf("a long name: err = %v", err)
	}
	if _, _, err := readODS(t, ods(t, "", odsSheet("Empty", odsRows(nil)))); !errors.Is(err, ErrNoText) {
		t.Errorf("a workbook without values: err = %v", err)
	}
}

// libreOfficeSheet is the markup of a workbook as LibreOffice writes it: settings and forms
// that stand beside the cells, styles of numbers, repeated empty cells at the end of the rows,
// and a list of names behind the sheets.
const libreOfficeSheets = `<office:scripts/><table:calculation-settings table:automatic-find-labels="false"/>` +
	`<table:table table:name="Orders" table:style-name="ta1"><office:forms form:automatic-focus="false" xmlns:form="urn:oasis:names:tc:opendocument:xmlns:form:1.0"/>` +
	`<table:table-column-group><table:table-column table:style-name="co1" table:number-columns-repeated="2" table:default-cell-style-name="Default"/></table:table-column-group>` +
	`<table:table-column table:style-name="co2" table:default-cell-style-name="Default"/>` +
	`<table:table-header-rows><table:table-row table:style-name="ro1"><table:table-cell office:value-type="string" calcext:value-type="string"><text:p>Item</text:p></table:table-cell><table:table-cell office:value-type="string" calcext:value-type="string"><text:p>Price</text:p></table:table-cell><table:table-cell office:value-type="string" calcext:value-type="string"><text:p>Date</text:p></table:table-cell><table:table-cell table:number-columns-repeated="1021"/></table:table-row></table:table-header-rows>` +
	`<table:table-row-group><table:table-row table:style-name="ro1"><table:table-cell office:value-type="string" calcext:value-type="string"><text:p>Tea</text:p></table:table-cell><table:table-cell table:style-name="ce1" office:value-type="float" office:value="3.5" calcext:value-type="float"><text:p>3.50 €</text:p></table:table-cell><table:table-cell table:style-name="ce2" office:value-type="date" office:date-value="2024-03-01" calcext:value-type="date"><text:p>01/03/2024</text:p></table:table-cell><table:table-cell table:number-columns-repeated="1021"/></table:table-row></table:table-row-group>` +
	`<table:table-row table:style-name="ro1" table:number-rows-repeated="1048573"><table:table-cell table:number-columns-repeated="1024"/></table:table-row></table:table>` +
	`<table:named-expressions/>`

func TestODSAsLibreOfficeWritesIt(t *testing.T) {
	automatic := `<number:number-style xmlns:number="urn:oasis:names:tc:opendocument:xmlns:datastyle:1.0" style:name="N2"><number:number number:decimal-places="2"/></number:number-style>` +
		`<style:style style:name="co1" style:family="table-column"><style:table-column-properties fo:break-before="auto" style:column-width="2.258cm"/></style:style>` +
		`<style:style style:name="ro1" style:family="table-row"><style:table-row-properties style:row-height="0.452cm" fo:break-before="auto" style:use-optimal-row-height="true"/></style:style>` +
		`<style:style style:name="ta1" style:family="table" style:master-page-name="Default"><style:table-properties table:display="true" style:writing-mode="lr-tb"/></style:style>`
	text, parts, err := readODS(t, ods(t, automatic, libreOfficeSheets))
	if err != nil {
		t.Fatal(err)
	}
	want := domain.FormatSheets([]domain.SheetTable{{Name: "Orders", Rows: [][]string{{"Item", "Price", "Date"}, {"Tea", "3.5", "2024-03-01"}}}})
	if text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
	if parts != (domain.HiddenParts{}) {
		t.Errorf("hidden = %+v", parts)
	}
}

func TestODSIgnoresWhatIsNoCountOrNoText(t *testing.T) {
	// A count that is no number, or below one, is one. Shapes on a sheet, text that a cell hides and
	// pictures in a cell are no text of the cell.
	hiddenText := `<text:p>shown<text:hidden-text text:is-hidden="true"> not shown</text:hidden-text><draw:frame><draw:text-box><text:p>boxed</text:p></draw:text-box></draw:frame></text:p>`
	rows := `<table:table-row table:number-rows-repeated="x"><table:table-cell table:number-columns-repeated="0" office:value-type="string">` + hiddenText + `</table:table-cell><table:table-cell office:value-type="string"><text:p>b<text:s text:c="y"/>c</text:p></table:table-cell></table:table-row>` +
		`<table:table-row><table:table-cell office:value-type="string"><text:p>d</text:p></table:table-cell><table:table-cell office:value-type="float" office:value="1"><text:p>1</text:p></table:table-cell></table:table-row>`
	shapes := `<table:shapes><draw:frame><draw:text-box><text:p>shape text</text:p></draw:text-box></draw:frame></table:shapes>`
	text, _, err := readODS(t, ods(t, "", odsSheet("S", shapes+rows)))
	if err != nil {
		t.Fatal(err)
	}
	if want := domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"shown", "b c"}, {"d", "1"}}}}); text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}

func TestODSHiddenRowThatIsRepeatedCountsEachTime(t *testing.T) {
	rows := odsRows([]string{"Name", "Count"}) + `<table:table-row table:visibility="collapse" table:number-rows-repeated="3">` + odfCellXML("a") + odfCellXML("#1") + `</table:table-row>`
	if _, hidden, err := readODS(t, ods(t, "", odsSheet("S", rows))); err != nil || hidden.Rows != 3 {
		t.Errorf("hidden = %+v, err = %v", hidden, err)
	}
}

func TestODSCellsThatStandInPlaceOfNumbersCountAsNumbers(t *testing.T) {
	for kind, want := range map[string]bool{"float": true, "percentage": true, "currency": true, "date": true, "time": true, "boolean": true, "string": false, "": false} {
		if got := (&odsCell{kind: kind}).isNumber("text"); got != want {
			t.Errorf("a cell of type %q is a number: %v, want %v", kind, got, want)
		}
	}
	for text, want := range map[string]bool{"—": true, "-": true, "...": true, "n/a": false} {
		if got := (&odsCell{kind: "string"}).isNumber(text); got != want {
			t.Errorf("the text %q stands in place of a number: %v, want %v", text, got, want)
		}
	}
	if !(&odsCell{kind: "string", calc: "error"}).isNumber("#DIV/0!") {
		t.Error("an error is not a number")
	}
}

func TestODSStoresValuesAsAWorkbookDoes(t *testing.T) {
	cell := func(attributes, shown string) string {
		return `<table:table-cell ` + attributes + `><text:p>` + shown + `</text:p></table:table-cell>`
	}
	tests := []struct{ name, attributes, shown, want string }{
		{"a number as it is stored", `office:value-type="float" office:value="94958570.5500152"`, "94,958,570.55", "94958570.5500152"},
		{"fifteen digits", `office:value-type="float" office:value="0.30000000000000004"`, "0.30", "0.3"},
		{"a currency without its sign", `office:value-type="currency" office:currency="EUR" office:value="12.5"`, "12,50 €", "12.5"},
		{"a share with its percent sign", `office:value-type="percentage" office:value="0.255"`, "26%", "25.5%"},
		{"a day", `office:value-type="date" office:date-value="2026-03-24"`, "24/03/2026", "2026-03-24"},
		{"a day with its time", `office:value-type="date" office:date-value="2026-03-24T13:45:00"`, "24/03/2026 13:45", "2026-03-24 13:45:00"},
		{"seconds that are rounded", `office:value-type="date" office:date-value="2024-01-05T18:01:31.96"`, "05/01/2024", "2024-01-05 18:01:32"},
		{"a time over a day", `office:value-type="time" office:time-value="PT36H00M00S"`, "36:00:00", "36:00:00"},
		{"a time of the day", `office:value-type="time" office:time-value="PT09H05M03S"`, "9:05 AM", "09:05:03"},
		{"a truth", `office:value-type="boolean" office:boolean-value="false"`, "Falsch", "FALSE"},
		{"a time that is a fraction short", `office:value-type="time" office:time-value="PT13H44M59.999999999S"`, "13:45", "13:45:00"},
		{"a text that its format decorates", `office:value-type="string" office:string-value="-"`, ".  ", "-"},
		{"a text without a value", `office:value-type="string" office:string-value=""`, "shown", "shown"},
		{"an error as a text", `office:value-type="string" office:string-value="" calcext:value-type="error"`, "#N/A", "#N/A"},
		{"an error that is saved as 0", `office:value-type="float" office:value="0"`, "#DIV/0!", "#DIV/0!"},
		{"an error of a share", `office:value-type="percentage" office:value="0"`, "Err:502", "Err:502"},
		{"a number that a sign precedes", `office:value-type="float" office:value="7"`, "# 7", "7"},
		{"zeros in front of a number", `office:value-type="float" office:value="1067"`, "01067", "01067"},
		{"a fraction with a zero in front", `office:value-type="float" office:value="1.5"`, "01.5", "1.5"},
		{"a number without a usable value", `office:value-type="float" office:value="NaN"`, "n/a", "n/a"},
		{"a time that is no time", `office:value-type="time" office:time-value="PT1S5M"`, "soon", "soon"},
		{"a time that is no number", `office:value-type="time" office:time-value="PTNaNS"`, "soon", "soon"},
		{"a number without a value", `office:value-type="float"`, "7", "7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			head := `<table:table-row>` + cell(`office:value-type="string"`, "Name") + `</table:table-row>`
			row := `<table:table-row>` + cell(tt.attributes, tt.shown) + `</table:table-row>`
			text, _, err := readODS(t, ods(t, "", odsSheet("S", head+row)))
			if err != nil {
				t.Fatal(err)
			}
			tables, err := domain.ParseSheets(text)
			if err != nil || len(tables) != 1 || len(tables[0].Rows) != 2 {
				t.Fatalf("tables = %v, err = %v", tables, err)
			}
			if got := tables[0].Rows[1][0]; got != tt.want {
				t.Errorf("cell = %q, want %q", got, tt.want)
			}
		})
	}
}
