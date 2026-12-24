package extractor

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

func sheetsOf(t *testing.T, b testutil.XLSXBook) []domain.SheetTable {
	t.Helper()
	text, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(b.Data(t)))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := domain.ParseSheets(text)
	if err != nil {
		t.Fatal(err)
	}
	return tables
}

func TestXLSXReadsStoredValues(t *testing.T) {
	styles := `<numFmts><numFmt numFmtId="164" formatCode="[h]:mm"/><numFmt numFmtId="165" formatCode="00000"/></numFmts>
		<cellXfs><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="10"/><xf numFmtId="164"/><xf numFmtId="165"/></cellXfs>`
	shared := `<si><t>plain</t></si><si><r><t>two </t></r><r><t>runs</t></r><rPh sb="0" eb="1"><t>aside</t></rPh></si><si><t>a_x000D_
b _x005F_x0041_ _x0007_c</t></si>`
	for _, tt := range []struct{ name, cell, want string }{
		{"shared text", `t="s"><v>0</v>`, "plain"},
		{"runs without phonetic text", `t="s"><v>1</v>`, "two runs"},
		{"escapes", `t="s"><v>2</v>`, "a\nb _x0041_  c"},
		{"inline text", `t="inlineStr"><is><t> x </t></is>`, " x "},
		{"number", `><v>1234.5</v>`, "1234.5"},
		{"number with noise", `t="n"><v>16.499999999999996</v>`, "16.5"},
		{"text of digits", `t="str"><v>00420</v>`, "00420"},
		{"result of a formula", `><f>SUM(A1:A9)</f><v>45</v>`, "45"},
		{"text of a formula", `t="str"><f>A1&amp;B1</f><v>ab</v>`, "ab"},
		{"empty text of a formula", `t="str"><f>A1&amp;B1</f><v></v>`, ""},
		{"date", `s="1"><v>45352</v>`, "2024-03-01"},
		{"date as text with a zone", `t="d"><v>2024-03-01T13:45:00Z</v>`, "2024-03-01 13:45:00"},
		{"date as text without seconds", `t="d"><v>2024-03-01T13:45</v>`, "2024-03-01 13:45:00"},
		{"escapes that are no character", `t="str"><v>_xD83D_ a_xFFFF_b</v>`, "_xD83D_ a b"},
		{"date as text", `t="d"><v>2024-03-01T13:45:00</v>`, "2024-03-01 13:45:00"},
		{"percent", `s="2"><v>0.125</v>`, "12.5%"},
		{"duration", `s="3"><v>1.5</v>`, "36:00:00"},
		{"leading zeros", `s="4"><v>420</v>`, "00420"},
		{"true", `t="b"><v>1</v>`, "TRUE"},
		{"false", `t="b"><v>0</v>`, "FALSE"},
		{"error", `t="e"><v>#N/A</v>`, "#N/A"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sheet := `<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>Key</t></is></c><c r="B1" t="inlineStr"><is><t>Value</t></is></c></row>
				<row r="3"><c r="A3"><v>1</v></c><c r="B3" ` + tt.cell + `</c></row></sheetData>`
			for _, strict := range []bool{false, true} {
				got := sheetsOf(t, testutil.XLSXBook{Strict: strict, Styles: styles, Shared: shared, Sheets: []string{sheet}})
				want := []domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Key", "Value"}, {"1", tt.want}}}}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("strict %t: tables = %q, want %q", strict, got, want)
				}
			}
		})
	}
}

func TestXLSXBuiltinNumberFormats(t *testing.T) {
	var styles, cells strings.Builder
	var want []string
	for i, tt := range []struct {
		ids, value, want string
	}{
		{"9 10", "0.5", "50%"},
		{"14 15 16 17 27 28 29 30 31 36 50 51 52 53 54 55 56 57 58", "45352", "2024-03-01"},
		{"18 19 20 21 32 33 34 35 45", "0.75", "18:00:00"},
		{"22", "45352", "2024-03-01 00:00:00"},
		{"46", "1.25", "30:00:00"},
		{"47", "0.75", "18:00:00.0"},
		{"1 2 3 4 11 37 49", "0.75", "0.75"},
	} {
		if i == 0 {
			styles.WriteString(`<cellXfs><xf numFmtId="0"/>`)
		}
		for _, id := range strings.Fields(tt.ids) {
			fmt.Fprintf(&styles, `<xf numFmtId="%s"/>`, id)
			want = append(want, tt.want)
			fmt.Fprintf(&cells, `<row><c s="%d"><v>%s</v></c></row>`, len(want), tt.value)
		}
	}
	tables := sheetsOf(t, testutil.XLSXBook{Styles: styles.String() + "</cellXfs>", Sheets: []string{"<sheetData><row><c><v>1</v></c></row>" + cells.String() + "</sheetData>"}})
	for i, row := range tables[0].Rows[1:] {
		if row[0] != want[i] {
			t.Errorf("style %d = %q, want %q", i+1, row[0], want[i])
		}
	}
}

func TestXLSXHiddenParts(t *testing.T) {
	// Columns 2 and 3 are hidden, but only 2 has a value. Row 3 is hidden, and so is row 4 without one.
	columns := `<cols><col min="2" max="3" hidden="1"/><col min="1" max="4"/></cols>`
	rows := testutil.XLSXRows([]string{"Key", "Code", "", "Value"}, []string{"a", "x", "", "#1"}, []string{"b", "y", "", "#2"}, []string{" "})
	rows = strings.NewReplacer(`<row r="3"`, `<row r="3" hidden="1"`, `<row r="4"`, `<row r="4" hidden="true"`).Replace(rows)
	b := testutil.XLSXBook{States: []string{"visible", "hidden", "veryHidden"}, Sheets: []string{columns + rows, testutil.XLSXRows([]string{"Old", "Value"}, []string{"a", "#2"}), "not read"}}
	text, book, err := workbookText(t.Context(), b.Data(t), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if want := (domain.HiddenParts{Sheets: 2, Rows: 1, Columns: 1}); book.hidden != want {
		t.Errorf("hidden = %+v, want %+v", book.hidden, want)
	}
	if want := "\"\fS1\"\nKey\tCode\tValue\na\tx\t1\nb\ty\t2"; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
	b.States[0] = "hidden"
	if _, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(b.Data(t))); !errors.Is(err, ErrNoText) {
		t.Errorf("only hidden Sheets: error = %v, want ErrNoText", err)
	}
}

func TestXLSXRowsAndColumnsWithoutASize(t *testing.T) {
	rows := testutil.XLSXRows([]string{"Key", "Code", "Value"}, []string{"a", "x", "#1"}, []string{"b", "y", "#2"})
	for _, tt := range []struct {
		name, column, row string
		want              domain.HiddenParts
	}{
		{"height 0", `width="8"`, `ht="0"`, domain.HiddenParts{Rows: 1}},
		{"width 0", `width="0.0"`, `ht="15"`, domain.HiddenParts{Columns: 1}},
		{"marked and without a size", `width="0" hidden="1"`, `ht="0" hidden="1"`, domain.HiddenParts{Rows: 1, Columns: 1}},
		{"no size given", ``, ``, domain.HiddenParts{}},
	} {
		sheet := `<cols><col min="2" max="2" ` + tt.column + `/></cols>` + strings.Replace(rows, `<row r="3"`, `<row r="3" `+tt.row, 1)
		text, hidden, err := ExtractWorkbook(t.Context(), bytes.NewReader(testutil.XLSXBook{Sheets: []string{sheet}}.Data(t)))
		if err != nil || hidden != tt.want {
			t.Errorf("%s: hidden = %+v, error = %v, want %+v", tt.name, hidden, err, tt.want)
		}
		if want := "\"\fS1\"\nKey\tCode\tValue\na\tx\t1\nb\ty\t2"; text != want {
			t.Errorf("%s: text = %q, want %q", tt.name, text, want)
		}
	}
}

func TestXLSXTables(t *testing.T) {
	for _, tt := range []struct {
		name  string
		sheet string
		want  []domain.SheetTable
	}{
		{"titles above the names", testutil.XLSXRows([]string{"Prices"}, []string{"As of", "", "2024"}, nil, []string{"Article", "Size", "Price"}, []string{"A17", "", "#5"}, nil, []string{"Source: shop"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"Prices", "As of | 2024"}, Rows: [][]string{{"Article", "Size", "Price"}, {"A17", "", "5"}, {"Source: shop", "", ""}}}}},
		{"empty columns and names", testutil.XLSXRows([]string{"", "Article", "", "Price", ""}, []string{"", "A17", "", "#5", "new"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Article", "Price", "column 3"}, {"A17", "5", "new"}}}}},
		{"group of names without merged cells", testutil.XLSXRows([]string{"District", "Schools", ""}, []string{"", "Classes", "Pupils"}, []string{"Mitte", "#12", "#271"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"District", "Schools / Classes", "Schools / Pupils"}, {"Mitte", "12", "271"}}}}},
		{"a line with a number above the names", testutil.XLSXRows([]string{"As of", "#2024"}, []string{"Article", "Size", "Price"}, []string{"A17", "L", "#5"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"As of | 2024"}, Rows: [][]string{{"Article", "Size", "Price"}, {"A17", "L", "5"}}}}},
		{"years above the names", testutil.XLSXRows([]string{"", "#2023", "", "#2024", ""}, []string{"Region", "Shops", "Staff", "Shops", "Staff"}, []string{"North", "#1", "#2", "#3", "#4"}) + testutil.XLSXMerged("B1:C1", "D1:E1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Region", "2023 / Shops", "2023 / Staff", "2024 / Shops", "2024 / Staff"}, {"North", "1", "2", "3", "4"}}}}},
		{"years as names", testutil.XLSXRows([]string{"", "#2023", "#2024"}, []string{"North", "#1", "#2"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "2023", "2024"}, {"North", "1", "2"}}}}},
		{"a column without a name", testutil.XLSXRows([]string{"Name", "", "Town"}, []string{"Ada", "Dr.", "Aach"}, []string{"Bob", "", "Bonn"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "column 2", "Town"}, {"Ada", "Dr.", "Aach"}, {"Bob", "", "Bonn"}}}}},
		{"a first row of texts below names with gaps", testutil.XLSXRows([]string{"No.", "Unit", "", "Town"}, []string{"", "Ada", "Dr.", "Aach"}, []string{"#2", "Bob", "", "Bonn"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"No.", "Unit", "column 3", "Town"}, {"", "Ada", "Dr.", "Aach"}, {"2", "Bob", "", "Bonn"}}}}},
		{"merged names", testutil.XLSXRows([]string{"District", "Schools", "", "Year"}, []string{"", "Classes", "Pupils", ""}, []string{"Mitte", "#12", "#271", "#2024"}) + testutil.XLSXMerged("A1:A2", "B1:C1", "D1:D2"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"District", "Schools / Classes", "Schools / Pupils", "Year"}, {"Mitte", "12", "271", "2024"}}}}},
		{"names in rows below a merged group", testutil.XLSXRows([]string{"School", "Funding", ""}, []string{"", "High", "Low"}, []string{"No.", "Needs", "Needs"}, []string{"#1", "#2", "#3"}) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"School / No.", "Funding / High / Needs", "Funding / Low / Needs"}, {"1", "2", "3"}}}}},
		{"merged rows repeat their value", testutil.XLSXRows([]string{"Region", "Town", "Shops"}, []string{"North", "Aach", "#1"}, []string{"covered", "Bonn", "#2"}, []string{"South", "Calw", "#3"}) + testutil.XLSXMerged("A2:A3"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Region", "Town", "Shops"}, {"North", "Aach", "1"}, {"North", "Bonn", "2"}, {"South", "Calw", "3"}}}}},
		{"two tables on a sheet", testutil.XLSXRows([]string{"Table 1"}, []string{"Year", "Firms"}, []string{"#2013", "#5"}, nil, []string{"Table 2"}, []string{"Type", "Staff"}, []string{"Broker", "#7"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"Table 1"}, Rows: [][]string{{"Year", "Firms"}, {"2013", "5"}}}, {Name: "S1 (2)", Titles: []string{"Table 2"}, Rows: [][]string{{"Type", "Staff"}, {"Broker", "7"}}}}},
		{"a later table with merged names", testutil.XLSXRows([]string{"Year", "Firms", "Staff"}, []string{"#2013", "#5", "#9"}, nil, []string{"District", "Schools", ""}, []string{"", "Classes", "Pupils"}, []string{"Mitte", "#12", "#271"}) + testutil.XLSXMerged("A4:A5", "B4:C4"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Year", "Firms", "Staff"}, {"2013", "5", "9"}}}, {Name: "S1 (2)", Titles: []string{}, Rows: [][]string{{"District", "Schools / Classes", "Schools / Pupils"}, {"Mitte", "12", "271"}}}}},
		{"a dash for a number below merged names", testutil.XLSXRows([]string{"District", "Schools", ""}, []string{"Mitte", "-", "-"}, []string{"Pankow", "#12", "#271"}) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"District", "Schools", "Schools (column 3)"}, {"Mitte", "-", "-"}, {"Pankow", "12", "271"}}}}},
		{"a dash for a number below years", testutil.XLSXRows([]string{"", "#2023", "#2024"}, []string{"North", "-", "-"}, []string{"South", "#1", "#2"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "2023", "2024"}, {"North", "-", "-"}, {"South", "1", "2"}}}}},
		{"years above an empty row", testutil.XLSXRows([]string{"", "#1995", "#2000"}, nil, []string{"Gini", "#0.25", "#0.26"}, nil, []string{"Palma", "#0.86", "#0.87"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "1995", "2000"}, {"Gini", "0.25", "0.26"}, {"Palma", "0.86", "0.87"}}}}},
		{"years above a line with the unit", testutil.XLSXRows([]string{"Tax", "Year"}, []string{"", "#2010", "#2011", "#2012", "#2013"}, []string{"", "EUR million"}, []string{"Trade", "#132", "#154", "#173", "#153"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Tax", "Year / 2010", "Year / 2011", "Year / 2012", "Year / 2013"}, {"", "EUR million", "", "", ""}, {"Trade", "132", "154", "173", "153"}}}}},
		{"names above an empty row and a line", testutil.XLSXRows([]string{"In years", "1992 / 94", "1994 / 96"}, nil, []string{"By sex"}, []string{"Men", "#72.8", "#73.3", "x"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"In years", "1992 / 94", "1994 / 96", "column 4"}, {"By sex", "", "", ""}, {"Men", "72.8", "73.3", "x"}}}}},
		{"a line above an empty row and years", testutil.XLSXRows([]string{"Table 1", "EUR"}, nil, []string{"Region", "#2022", "#2023"}, []string{"North", "#1", "#2"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"Table 1 | EUR"}, Rows: [][]string{{"Region", "2022", "2023"}, {"North", "1", "2"}}}}},
		{"a later table with years as names", testutil.XLSXRows([]string{"Region", "#2020", "#2021"}, []string{"North", "#1", "#2"}, nil, []string{"Table 2"}, []string{"Region", "#2022", "#2023"}, []string{"North", "#7", "#8"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Region", "2020", "2021"}, {"North", "1", "2"}}}, {Name: "S1 (2)", Titles: []string{"Table 2"}, Rows: [][]string{{"Region", "2022", "2023"}, {"North", "7", "8"}}}}},
		{"a later table with names below merged years", testutil.XLSXRows([]string{"Type", "Firms", "Value", "Firms", "Value"}, []string{"A", "#1", "#2", "#3", "#4"}, nil, []string{"", "#2016", "", "#2017", ""}, []string{"Kind", "Direct", "Other", "Direct", "Other"}, []string{"Shop", "#5", "#6", "#7", "#8"}) + testutil.XLSXMerged("B4:C4", "D4:E4"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Type", "Firms", "Value", "Firms (column 4)", "Value (column 5)"}, {"A", "1", "2", "3", "4"}}}, {Name: "S1 (2)", Titles: []string{}, Rows: [][]string{{"Kind", "2016 / Direct", "2016 / Other", "2017 / Direct", "2017 / Other"}, {"Shop", "5", "6", "7", "8"}}}}},
		{"a row that misses its number has no names", testutil.XLSXRows([]string{"Name", "Town", "Count"}, []string{"Ada", "Aach", "#5"}, nil, []string{"Bob", "Bonn"}, []string{"Cid", "Calw", "#7"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Town", "Count"}, {"Ada", "Aach", "5"}, {"Bob", "Bonn", ""}, {"Cid", "Calw", "7"}}}}},
		{"names in three rows", testutil.XLSXRows([]string{"Name", "Sales", "", "Age"}, []string{"", "Net", "Gross"}, []string{"", "EUR", "EUR", "years"}, []string{"Ada", "#1", "#2", "#31"}) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Sales / Net / EUR", "Sales / Gross / EUR", "Age / years"}, {"Ada", "1", "2", "31"}}}}},
		{"a merged name ends with its area", testutil.XLSXRows([]string{"District", "Schools"}, []string{"", "Classes", "Pupils", "Area"}, []string{"City"}, []string{"Mitte", "#1", "#2", "#3"}) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"District", "Schools / Classes", "Schools / Pupils", "Area"}, {"City", "", "", ""}, {"Mitte", "1", "2", "3"}}}}},
		{"a name that reaches over two rows counts once", testutil.XLSXRows([]string{"District", "Schools", ""}, []string{"", "Classes", "Pupils"}, []string{"", "", "total"}, []string{"Mitte", "#1", "#2"}) + testutil.XLSXMerged("A1:A3", "B1:C1", "B2:B3"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"District", "Schools / Classes", "Schools / Pupils / total"}, {"Mitte", "1", "2"}}}}},
		{"texts after an empty row below merged names", testutil.XLSXRows([]string{"District", "Schools", ""}, nil, []string{"Mitte", "closed", "closed"}, []string{"Pankow", "#1", "#2"}) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"District", "Schools", "Schools (column 3)"}, {"Mitte", "closed", "closed"}, {"Pankow", "1", "2"}}}}},
		{"remarks without a name", testutil.XLSXRows([]string{"Name", "Town"}, []string{"Ada", "", "late", "new"}, []string{"Bob", "Bonn"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Town", "column 3", "column 4"}, {"Ada", "", "late", "new"}, {"Bob", "Bonn", "", ""}}}}},
		{"true and false below merged names", strings.NewReplacer(`r="B3"`, `r="B3" t="b"`, `r="C3"`, `r="C3" t="b"`).Replace(testutil.XLSXRows([]string{"Name", "Rights", "", "Age"}, []string{"", "Read", "Write"}, []string{"Ada", "#1", "#0"}, []string{"Bob", "#1", "#1", "#31"})) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Rights / Read", "Rights / Write", "Age"}, {"Ada", "TRUE", "FALSE", ""}, {"Bob", "1", "1", "31"}}}}},
		{"an error below years", strings.NewReplacer(`r="B2"><v>1`, `r="B2" t="e"><v>#N/A`, `r="C2"><v>1`, `r="C2" t="e"><v>#N/A`).Replace(testutil.XLSXRows([]string{"", "#2023", "#2024"}, []string{"North", "#1", "#1"}, []string{"South", "#1", "#2"})),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "2023", "2024"}, {"North", "#N/A", "#N/A"}, {"South", "1", "2"}}}}},
		{"areas that overlap", testutil.XLSXRows([]string{"a", "b", "c"}, []string{"x", "y", "#1"}) + testutil.XLSXMerged("A2:B2", "B2:C2"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"a", "b", "c"}, {"x", "", "1"}}}}},
		{"the mark of a sheet in the first cell of a row", testutil.XLSXRows([]string{"Key", "Value"}, []string{"_x000C_S2", "#5"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Key", "Value"}, {" S2", "5"}}}}},
		{"no value next to a formula", `<sheetData><row r="1"><c r="A1"><v>1</v></c></row><row r="2"><c r="A2"><f>1+1</f><v>2</v></c><c r="B2"/></row></sheetData>`,
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"1"}, {"2"}}}}},
		{"a unit above an empty row and names", testutil.XLSXRows([]string{"", "Unit:", "EUR"}, nil, []string{"Region", "Sales", "Costs", "Place"}, []string{"North", "#1", "#2", "Aach"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"Unit: | EUR"}, Rows: [][]string{{"Region", "Sales", "Costs", "Place"}, {"North", "1", "2", "Aach"}}}}},
		{"values that could be years", testutil.XLSXRows([]string{"Name", "Opened", "Closed"}, []string{"Ada", "#1990", "#1995"}, nil, []string{"Bob", "#1991", "#1996"}, []string{"Cid", "#1992", "#1997"}, nil, []string{"Dan", "", "#2000"}, []string{"Eve", "#3", "#4"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Opened", "Closed"}, {"Ada", "1990", "1995"}, {"Bob", "1991", "1996"}, {"Cid", "1992", "1997"}, {"Dan", "", "2000"}, {"Eve", "3", "4"}}}}},
		{"a source between two empty rows", testutil.XLSXRows([]string{"Region", "Firms"}, []string{"North", "#1"}, nil, []string{"Source", "Office"}, nil, []string{"Total", "#1"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Region", "Firms"}, {"North", "1"}, {"Source", "Office"}, {"Total", "1"}}}}},
		{"a unit below years in a small table", testutil.XLSXRows([]string{"", "#1995", "#2000"}, []string{"", "in EUR"}, []string{"Tax", "#132", "#154"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "1995", "2000"}, {"", "in EUR", ""}, {"Tax", "132", "154"}}}}},
		{"an empty row below a date", testutil.XLSXRows([]string{"As of", "#2024", ""}, nil, []string{"", "#1995", "#2000"}, []string{"Gini", "#0.25", "#0.26"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"As of | 2024"}, Rows: [][]string{{"column 1", "1995", "2000"}, {"Gini", "0.25", "0.26"}}}}},
		{"an empty row below a date and two columns", testutil.XLSXRows([]string{"As of", "#2024"}, nil, []string{"Name", "Amount"}, []string{"Ada", "#1"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"As of | 2024"}, Rows: [][]string{{"Name", "Amount"}, {"Ada", "1"}}}}},
		{"years and an open end below merged names", testutil.XLSXRows([]string{"", "Mayor", "", "Council", ""}, []string{"Ada", "#1990", "#1995", "#1988", "#1990"}, []string{"Bob", "#1995", "-", "#1991", "#1995"}) + testutil.XLSXMerged("B1:C1", "D1:E1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "Mayor", "Mayor (column 3)", "Council", "Council (column 5)"}, {"Ada", "1990", "1995", "1988", "1990"}, {"Bob", "1995", "-", "1991", "1995"}}}}},
		{"years below merged names", testutil.XLSXRows([]string{"", "Survey", "", "Census", ""}, []string{"", "#2008", "#2009", "#2008", "#2009"}, []string{"Gini", "#1", "#2", "#3", "#4"}) + testutil.XLSXMerged("B1:C1", "D1:E1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "Survey / 2008", "Survey / 2009", "Census / 2008", "Census / 2009"}, {"Gini", "1", "2", "3", "4"}}}}},
		{"years below merged names and a text without one", testutil.XLSXRows([]string{"", "Survey", "", "Census", ""}, []string{"Share", "#2008", "#2009", "#2008", "#2009"}, nil, []string{"All", "#1", "#2", "#3", "#4"}) + testutil.XLSXMerged("B1:C1", "D1:E1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Share", "Survey / 2008", "Survey / 2009", "Census / 2008", "Census / 2009"}, {"All", "1", "2", "3", "4"}}}}},
		{"values that are years below merged names", testutil.XLSXRows([]string{"Name", "Open", ""}, []string{"Ada", "#1990", "#1995"}, []string{"Bob", "#3", "#4"}) + testutil.XLSXMerged("B1:C1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Open", "Open (column 3)"}, {"Ada", "1990", "1995"}, {"Bob", "3", "4"}}}}},
		{"only values that are years below merged names", testutil.XLSXRows([]string{"", "Open", "", "Closed", ""}, []string{"Ada", "#1990", "#1995", "#1991", "#1996"}, []string{"Bob", "#1992", "#1997", "#1993", "#1998"}) + testutil.XLSXMerged("B1:C1", "D1:E1"),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"column 1", "Open", "Open (column 3)", "Closed", "Closed (column 5)"}, {"Ada", "1990", "1995", "1991", "1996"}, {"Bob", "1992", "1997", "1993", "1998"}}}}},
		{"an empty row inside a table", testutil.XLSXRows([]string{"Name", "Town"}, []string{"Ada", "Aach"}, nil, []string{"Bob", "Bonn"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Name", "Town"}, {"Ada", "Aach"}, {"Bob", "Bonn"}}}}},
		{"one column", testutil.XLSXRows([]string{"Town"}, []string{"Aach"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{}, Rows: [][]string{{"Town"}, {"Aach"}}}}},
		{"lines alone", testutil.XLSXRows([]string{"About this file"}, []string{"", "Call us"}),
			[]domain.SheetTable{{Name: "S1", Titles: []string{"About this file", "Call us"}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := sheetsOf(t, testutil.XLSXBook{Sheets: []string{tt.sheet}}); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tables = %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestXLSXLeavesOutForeignElements(t *testing.T) {
	foreign := `<x:c xmlns:x="other"><x:v>9</x:v></x:c>`
	sheet := `<sheetData><row r="1"><c r="A1"><v>1</v></c>` + foreign + `<c r="B1"><v>2<x:v xmlns:x="other"/>3</v></c></row>` +
		strings.Repeat(`<x:row xmlns:x="other"/>`, 3) + `<row r="2"><c r="A2"><v>4</v></c></row></sheetData>`
	book, err := readWorkbook(t.Context(), testutil.XLSXBook{Sheets: []string{sheet}}.Data(t), 1000)
	if err != nil {
		t.Fatal(err)
	}
	want := []sheetRow{
		{number: 1, cells: []sheetCell{{column: 1, text: "1", number: true}, {column: 2, text: "23", number: true}}},
		{number: 2, cells: []sheetCell{{column: 1, text: "4", number: true}}},
	}
	if got := book.sheets[0].rows; !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v, want %+v", got, want)
	}
}

func TestXLSXSheetNames(t *testing.T) {
	two := testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"}, nil, []string{"Type", "Staff"}, []string{"Broker", "#7"})
	one := testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"})
	var names []string
	for _, table := range sheetsOf(t, testutil.XLSXBook{Names: []string{"Shops", "Shops (2)", "two&#10;lines"}, Sheets: []string{two, one, one}}) {
		names = append(names, table.Name)
	}
	if want := []string{"Shops", "Shops (3)", "Shops (2)", "two lines"}; !reflect.DeepEqual(names, want) {
		t.Errorf("names = %q, want %q", names, want)
	}
	long := testutil.XLSXBook{Names: []string{strings.Repeat("x", 256)}, Sheets: []string{one}}
	var refused *TableError
	if _, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(long.Data(t))); !errors.As(err, &refused) {
		t.Errorf("long name: error = %v, want a table error", err)
	}
	same := testutil.XLSXBook{Names: []string{"Shops", "Old", "Shops"}, States: []string{"", "hidden"}, Sheets: []string{one, one, one}}
	_, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(same.Data(t)))
	if !errors.As(err, &refused) || refused.Error() != "sheet 2 has the name of another sheet; rename it" {
		t.Errorf("two sheets with one name: error = %v", err)
	}
	same.States[0] = "hidden" // Its tables are not read, so no name is there twice.
	if got := sheetsOf(t, same); len(got) != 1 || got[0].Name != "Shops" {
		t.Errorf("tables = %q, want one with the name of its sheet", got)
	}
}

func TestXLSXTableLimit(t *testing.T) {
	two := testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"}, nil, []string{"Type", "Staff"}, []string{"Broker", "#7"})
	one := testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"})
	data := testutil.XLSXBook{Sheets: []string{two, one}}.Data(t)
	for most, want := range map[int]string{3: "", 2: "the workbook has more than 2 tables; divide it", 1: "the workbook has more than 1 tables; divide it"} {
		book, err := readWorkbook(t.Context(), data, 1000)
		if err != nil {
			t.Fatal(err)
		}
		tables, err := book.tables(1000, most)
		var refused *TableError
		if want == "" {
			if err != nil || len(tables) != 3 {
				t.Errorf("a limit of %d: %d tables, error = %v", most, len(tables), err)
			}
		} else if !errors.As(err, &refused) || refused.Error() != want {
			t.Errorf("a limit of %d: error = %v, want %q", most, err, want)
		}
	}
}

// A sheet with many values or formats is no damaged file, so the refusal names it and what to do.
func TestXLSXPartsThatAreTooLarge(t *testing.T) {
	small := testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"})
	large := small + strings.Repeat(" ", maxDocumentXMLBytes)
	const limits = " is too large: unpacked, a sheet or the list of texts can have 16 MiB and the workbook 50 MiB; divide it, or clear the formats of empty cells"
	for _, tt := range []struct {
		name string
		book testutil.XLSXBook
		work uint64
		want string
	}{
		{"a sheet", testutil.XLSXBook{States: []string{"", "hidden"}, Sheets: []string{small, small, large}}, 0, "sheet 2" + limits},
		{"a hidden sheet", testutil.XLSXBook{States: []string{"", "hidden"}, Sheets: []string{small, large}}, 0, ""},
		{"the texts", testutil.XLSXBook{Shared: strings.Repeat(" ", maxDocumentXMLBytes), Sheets: []string{small}}, 0, "the workbook" + limits},
		{"all parts together", testutil.XLSXBook{Sheets: []string{small + strings.Repeat(" ", 1<<20)}}, maxDOCXXMLWorkBytes - 1<<20, "sheet 1" + limits},
	} {
		_, _, err := ExtractWorkbook(withDOCXDetectionWork(t.Context(), tt.work), bytes.NewReader(tt.book.Data(t)))
		var refused *TableError
		if tt.want == "" && err != nil || tt.want != "" && (!errors.As(err, &refused) || refused.Error() != tt.want) {
			t.Errorf("%s: error = %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestSheetRowCovers(t *testing.T) {
	row := sheetRow{cells: []sheetCell{{column: 2}, {column: 4, lastRow: 1, lastColumn: 6}, {column: 9}}}
	for column := 1; column <= 10; column++ {
		if got, want := row.covers(column), slices.Contains([]int{2, 4, 5, 6, 9}, column); got != want {
			t.Errorf("column %d: covers = %t, want %t", column, got, want)
		}
	}
	if (&sheetRow{}).covers(1) {
		t.Error("an empty row covers a column")
	}
}

func TestXLSXRefusals(t *testing.T) {
	cell := func(cell string) string {
		return `<sheetData><row r="1"><c r="A1"><v>1</v></c></row><row r="7">` + cell + `</row></sheetData>`
	}
	for _, tt := range []struct{ name, sheet, want string }{
		{"formula without a result", cell(`<c r="A7"><f>1+1</f></c>`), "sheet 1, near row 7, has a formula without its result"},
		{"formula with an empty result", cell(`<c r="A7"><f>1+1</f><v/></c>`), "a formula without its result"},
		{"text formula without a result", cell(`<c r="A7" t="str"><f>A1</f></c>`), "a formula without its result"},
		{"two values", cell(`<c r="A7"><v>1</v><v>2</v></c>`), "a cell with two values"},
		{"value beside a text", cell(`<c r="A7" t="inlineStr"><v>5</v></c>`), "does not fit the type"},
		{"text beside a number", cell(`<c r="A7"><is><t>a</t></is></c>`), "does not fit the type"},
		{"two texts", cell(`<c r="A7" t="inlineStr"><is><t>a</t></is><is><t>b</t></is></c>`), "a cell with two values"},
		{"neither true nor false", cell(`<c r="A7" t="b"><v>False</v></c>`), "neither true nor false"},
		{"style that is not listed", cell(`<c r="A7" s="1"><v>45352</v></c>`), "a style that does not exist"},
		{"text that is not listed", cell(`<c r="A7" t="s"><v>-1</v></c>`), "not in the list of texts"},
		{"unknown type", cell(`<c r="A7" t="x"><v>1</v></c>`), "unknown type"},
		{"no number", cell(`<c r="A7"><v>1e999</v></c>`), "number that cannot be read"},
		{"not a number", cell(`<c r="A7"><v>NaN</v></c>`), "number that cannot be read"},
		{"cell of another row", cell(`<c r="A8"><v>1</v></c>`), "not in their order"},
		{"cell twice", cell(`<c r="B7"><v>1</v></c><c r="B7"><v>1</v></c>`), "not in their order"},
		{"column beyond the last", cell(`<c r="XFE7"><v>1</v></c>`), "without a valid address"},
		{"cells beyond the last column", cell(strings.Repeat("<c/>", maxSheetColumns+1)), "more than 16384 columns"},
		{"row beyond the last", `<sheetData><row r="1048577"/></sheetData>`, "more than 1048576 rows"},
		{"row before the last one", `<sheetData><row r="2"/><row r="1"/></sheetData>`, "rows that are not in their order"},
		{"merged area that ends before it starts", `<sheetData/>` + testutil.XLSXMerged("B2:A1"), "without a valid address"},
		{"merged area without an address", `<sheetData/>` + testutil.XLSXMerged("A1:"), "without a valid address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(testutil.XLSXBook{Sheets: []string{tt.sheet}}.Data(t)))
			var refused *TableError
			if !errors.As(err, &refused) || !strings.Contains(refused.Error(), tt.want) {
				t.Errorf("error = %v, want a table error with %q", err, tt.want)
			}
		})
	}
}

func TestXLSXTextLimit(t *testing.T) {
	long := strings.Repeat("x", 600)
	for name, sheet := range map[string]string{
		"cells":              testutil.XLSXRows([]string{long, long}),
		"merged name":        testutil.XLSXRows([]string{long, "", "x"}, []string{"a", "b", "c"}, []string{"#1", "#2", "#3"}) + testutil.XLSXMerged("A1:B1"),
		"merged rows":        testutil.XLSXRows([]string{"a", "b"}, []string{long, "#1"}, []string{"", "#2"}, []string{"", "#3"}) + testutil.XLSXMerged("A2:A4"),
		"overlapping merged": testutil.XLSXRows([]string{"a", "b"}, []string{long, long[:300]}, []string{"", "#2"}) + testutil.XLSXMerged("A2:B3", "B2:B3"),
	} {
		_, _, err := workbookText(t.Context(), testutil.XLSXBook{Sheets: []string{sheet}}.Data(t), 1000)
		if !errors.Is(err, ErrContentTooLarge) {
			t.Errorf("%s: error = %v, want ErrContentTooLarge", name, err)
		}
	}
}

// The names of all tables count together, as the text of all sheets does.
func TestXLSXNamesOfAllTablesCountTogether(t *testing.T) {
	rows := [][]string{{strings.Repeat("x", 9000), "b"}}
	for range 500 {
		rows = append(rows, []string{"#1", "#2"})
	}
	sheet := testutil.XLSXRows(rows...)
	if _, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(testutil.XLSXBook{Sheets: []string{sheet}}.Data(t))); err != nil {
		t.Errorf("one table: %v", err)
	}
	var refused *TableError
	if _, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(testutil.XLSXBook{Sheets: []string{sheet, sheet}}.Data(t))); !errors.As(err, &refused) {
		t.Errorf("two tables: error = %v, want a table error", err)
	}
}

// Programs that calculate nothing store 0 or an old result, and ask for the calculation.
func TestXLSXResultsThatWaitForCalculation(t *testing.T) {
	b := testutil.XLSXBook{Calc: `fullCalcOnLoad="1"`, Sheets: []string{`<sheetData><row r="1"><c r="A1"><f>6*7</f><v>0</v></c></row></sheetData>`}}
	var refused *TableError
	if _, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(b.Data(t))); !errors.As(err, &refused) {
		t.Errorf("error = %v, want a table error", err)
	}
	b.Sheets[0] = testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"})
	if got := sheetsOf(t, b); len(got) != 1 {
		t.Errorf("tables = %q, want one, because no formula waits", got)
	}
}

func TestXLSXTextOfTheLimitFits(t *testing.T) {
	rows, areas := [][]string{{"a", "b", "c"}}, []string{}
	for i := 2; i < 40; i += 2 {
		rows = append(rows, []string{"x", "y", "#1"}, []string{"", "", "#2"})
		areas = append(areas, fmt.Sprintf("A%d:A%d", i, i+1), fmt.Sprintf("B%d:B%d", i, i+1))
	}
	data := testutil.XLSXBook{Sheets: []string{testutil.XLSXRows(rows...) + testutil.XLSXMerged(areas...)}}.Data(t)
	text, _, err := workbookText(t.Context(), data, 10000)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := workbookText(t.Context(), data, len(text)); err != nil {
		t.Errorf("a limit of the %d bytes of the text: %v", len(text), err)
	}
	if _, _, err := workbookText(t.Context(), data, len(text)-1); !errors.Is(err, ErrContentTooLarge) {
		t.Errorf("one byte less: error = %v, want ErrContentTooLarge", err)
	}
}

func TestXLSXSheetRelations(t *testing.T) {
	table := testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"})
	for _, tt := range []struct {
		name, state string
		last        [2]string
		want        string
	}{
		{"chart", "", [2]string{"chartsheet", "worksheets/sheet3.xml"}, ""},
		{"dialog", "", [2]string{"dialogsheet", "worksheets/sheet3.xml"}, ""},
		{"unknown kind", "", [2]string{"other", "worksheets/sheet3.xml"}, "invalid"},
		{"the cells of another sheet", "", [2]string{"worksheet", "worksheets/sheet2.xml"}, "sheet 3 has the cells of another sheet"},
		{"hidden sheets have no position", "hidden", [2]string{"worksheet", "worksheets/sheet2.xml"}, "sheet 2 has the cells of another sheet"},
	} {
		b := testutil.XLSXBook{Sheets: []string{table, table, table}, States: []string{tt.state}, Last: tt.last}
		_, err := (&xlsxExtractor{}).Extract(t.Context(), bytes.NewReader(b.Data(t)))
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: error = %v, want %q", tt.name, err, tt.want)
		}
	}
}
