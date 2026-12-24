package extractor

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// FuzzXLSXSheet changes the markup of a sheet and a number format. A changed package would
// rarely pass the checksum of its parts.
func FuzzXLSXSheet(f *testing.F) {
	for _, sheet := range []string{
		testutil.XLSXRows([]string{"Title"}, nil, []string{"Group", "", "Name"}, []string{"a", "b", "c"}, []string{"x", "#1", "#2"}) + testutil.XLSXMerged("A3:B3", "C3:C4"),
		testutil.XLSXRows([]string{"Year", "Firms"}, []string{"#2013", "#5"}, nil, []string{"Table 2"}, []string{"Type", "Staff"}, []string{"Broker", "#7"}),
		testutil.XLSXRows([]string{"Region", "Town"}, []string{"North", "Aach"}, []string{"", "Bonn"}) + testutil.XLSXMerged("A2:A9", "A2:B3", "B1:XFD1048576"),
		`<cols><col min="1" max="2" hidden="1"/></cols><sheetData><row hidden="1"><c t="s"><v>0</v></c><c t="b"><v>1</v></c></row><row r="9"><c r="B9" s="1"><f>A1</f><v>45352.5</v></c><c t="e"><v>#N/A</v></c></row></sheetData>`,
		`<sheetData><row><c t="inlineStr"><is><r><t>_x000C_a</t></r><rPh><t>b</t></rPh></is></c><c t="str"><f/><v/></c><c t="d"><v>2024-03-01T13:45:00Z</v></c></row></sheetData>`,
		testutil.XLSXRows([]string{"Key", "Value"}, []string{"_x000C_S2", "#5"}),
	} {
		f.Add(sheet, `[$-407]d. mmm yy" h";@`)
		f.Add(sheet, "[h]:mm:ss")
		f.Add(sheet, "0000%")
	}
	f.Fuzz(func(t *testing.T, sheet, format string) {
		if len(sheet) > 64<<10 || len(format) > 1<<10 || strings.Contains(sheet, "</worksheet") {
			t.Skip()
		}
		var code bytes.Buffer
		if err := xml.EscapeText(&code, []byte(format)); err != nil {
			t.Skip()
		}
		book := testutil.XLSXBook{
			Styles: `<numFmts><numFmt numFmtId="164" formatCode="` + code.String() + `"/></numFmts><cellXfs><xf numFmtId="0"/><xf numFmtId="164"/></cellXfs>`,
			Shared: `<si><t>shared</t></si>`,
			Sheets: []string{sheet, testutil.XLSXRows([]string{"Last", "Sheet"}, []string{"a", "#1"})},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		text, err := New(FileTypeXLSX).Extract(ctx, bytes.NewReader(book.Data(t)))
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("extraction took 5 seconds")
		}
		if err != nil {
			return
		}
		if !utf8.ValidString(text) || strings.ContainsAny(text, "\x00\r") || len(text) > domain.MaxContentBytes {
			t.Fatalf("invalid or excessive text of %d bytes", len(text))
		}
		tables, err := domain.ParseSheets(text)
		if err != nil || domain.FormatSheets(tables) != text {
			t.Fatalf("the stored text changes when it is read again: %v", err)
		}
		again, err := readWorkbook(ctx, book.Data(t), domain.MaxContentBytes)
		if err != nil {
			t.Fatal(err)
		}
		var stored strings.Builder
		for _, table := range tables {
			stored.WriteString(strings.Join(append(table.Titles, slices.Concat(table.Rows...)...), "\n") + "\n")
		}
		if first := again.sheets[0]; len(first.merged) == 0 {
			for _, row := range first.rows {
				for _, cell := range row.cells {
					if !strings.Contains(stored.String(), strings.TrimSpace(cell.text)) {
						t.Fatalf("the stored text has no %q", cell.text)
					}
				}
			}
		}
		if built, err := again.tables(domain.MaxContentBytes, maxWorkbookTables); err != nil || len(built) != len(tables) {
			t.Fatalf("%d tables are stored as %d", len(built), len(tables))
		}
		last := tables[len(tables)-1]
		if last.Name != "S2" || len(last.Rows) != 2 || !slices.Equal(last.Rows[1], []string{"a", "1"}) {
			t.Fatalf("the last table is %q", last)
		}
		for _, table := range tables {
			for _, row := range table.Rows {
				if len(row) != len(table.Rows[0]) {
					t.Fatalf("a row of %q has %d cells for %d names", table.Name, len(row), len(table.Rows[0]))
				}
			}
		}
	})
}
