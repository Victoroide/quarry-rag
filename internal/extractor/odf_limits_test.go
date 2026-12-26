package extractor

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

func TestODTSpacesCountBeforeTheyAreWritten(t *testing.T) {
	for name, body := range map[string]string{
		"spaces":                `<text:p>a<text:s text:c="1000000000"/>b</text:p>`,
		"spaces over a limit":   `<text:p>a<text:s text:c="99999999999999999999999999"/>b</text:p>`,
		"many groups of spaces": `<text:p>` + strings.Repeat(`a<text:s text:c="100000"/>`, 20) + `</text:p>`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := bounded(t, &odtExtractor{}, odt(t, "", "", `<text:p>Some text.</text:p>`+body))
			if !errors.Is(err, ErrContentTooLarge) {
				t.Fatalf("err = %v, want ErrContentTooLarge", err)
			}
		})
	}
}

func TestODTTextNeverExceedsTheLimit(t *testing.T) {
	numbered := `<text:list text:style-name="Numbers">` + strings.Repeat(`<text:list-item><text:p>x</text:p></text:list-item>`, 250000) + `</text:list>`
	text, err := bounded(t, &odtExtractor{}, odt(t, "", odtListStyles, `<text:p>Some text first.</text:p>`+numbered))
	if !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("a text of %d bytes: err = %v", len(text), err)
	}
	// The same for footnotes, which wait for the end of the body.
	notes := strings.Repeat(`<text:p>y<text:note text:note-class="footnote"><text:note-body><text:p>`+strings.Repeat("z", 60)+`</text:p></text:note-body></text:note></text:p>`, 30000)
	if text, err := bounded(t, &odtExtractor{}, odt(t, "", "", `<text:p>Some text first.</text:p>`+notes)); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("a text of %d bytes: err = %v", len(text), err)
	}
}

func TestSpacesThatAreLeftOutCountToo(t *testing.T) {
	// Each paragraph or cell is blank in the end, so nothing is written: still, a file of thousands
	// of them must not make the reader build a million spaces for each.
	blank := strings.Repeat(`<text:p><text:s text:c="900000"/></text:p>`, 5000)
	if _, err := bounded(t, &odtExtractor{}, odt(t, "", "", `<text:p>Some text first.</text:p>`+blank)); !errors.Is(err, ErrContentTooLarge) {
		t.Errorf("text: err = %v", err)
	}
	cells := strings.Repeat(`<table:table-cell><text:p><text:s text:c="900000"/></text:p></table:table-cell>`, 5000)
	if _, err := bounded(t, &odsExtractor{}, ods(t, "", odsSheet("S", `<table:table-row>`+cells+`</table:table-row>`))); !errors.Is(err, ErrContentTooLarge) {
		t.Errorf("workbook: err = %v", err)
	}
}

func TestODFLongNamesOfStylesAreLookedUpOnce(t *testing.T) {
	name := strings.Repeat("n", 1<<20)
	styles := `<style:style style:name="` + name + `" style:family="text" style:parent-style-name="` + name + `"/>` +
		`<style:style style:name="Gone" style:family="paragraph" style:parent-style-name="` + name + `"/>` +
		`<style:style style:name="Loop" style:family="text" style:parent-style-name="` + name + `"/><style:style style:name="Listed" style:family="paragraph" style:list-style-name="` + name + `"/>`
	spans := strings.Repeat(`<text:span text:style-name="Loop"/>`, 100000)
	body := `<text:p>Some text here.` + spans + `</text:p>` + strings.Repeat(`<text:h text:style-name="Listed"/><text:p text:style-name="Gone"/>`, 50000)
	if text, err := bounded(t, &odtExtractor{}, odt(t, "", styles, body)); err != nil || text != "Some text here." {
		t.Errorf("text = %.40q, err = %v", text, err)
	}
	sheet := odsSheet("S", `<table:table-row><table:table-cell><text:p>word`+spans+`</text:p></table:table-cell></table:table-row>`)
	if _, err := bounded(t, &odsExtractor{}, ods(t, styles, sheet)); err != nil {
		t.Errorf("workbook: err = %v", err)
	}
}

func TestODTSpacesThatFitAreAllWritten(t *testing.T) {
	text, err := bounded(t, &odtExtractor{}, odt(t, "", "", `<text:p>spaces<text:s text:c="800000"/>end</text:p>`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "spaces ") || !strings.HasSuffix(text, " end") || len(text) < 800000 {
		t.Errorf("text of %d bytes starts %q", len(text), text[:min(len(text), 40)])
	}
}

func TestODFDepthIsLimited(t *testing.T) {
	depth := strings.Repeat(`<text:span>`, maxDOCXXMLDepth+1) + "x" + strings.Repeat(`</text:span>`, maxDOCXXMLDepth+1)
	if _, err := bounded(t, &odtExtractor{}, odt(t, "", "", `<text:p>`+depth+`</text:p>`)); err == nil || !strings.Contains(err.Error(), "maximum depth") {
		t.Errorf("text: err = %v", err)
	}
	nested := strings.Repeat(`<table:table><table:table-row><table:table-cell>`, 100) + strings.Repeat(`</table:table-cell></table:table-row></table:table>`, 100)
	if _, err := bounded(t, &odsExtractor{}, ods(t, "", nested)); err == nil || !strings.Contains(err.Error(), "maximum depth") {
		t.Errorf("workbook: err = %v", err)
	}
}

func TestODFPartsAreLimited(t *testing.T) {
	padding := `<!--` + strings.Repeat("x", maxDocumentXMLBytes) + `-->`
	text := odfFile{mimetype: odfTextMimetype, content: odfContent("", `<office:text><text:p>Some text here.</text:p></office:text>`+padding)}.data(t)
	if _, err := bounded(t, &odtExtractor{}, text); err == nil || !strings.Contains(err.Error(), "maximum size") {
		t.Errorf("text: err = %v", err)
	}
	// All sheets of a workbook are one part, which can be as large as the parts of an Excel workbook.
	sheets := func(padding string) []byte {
		return odfFile{mimetype: odfSpreadsheetMimetype, content: odfContent("", `<office:spreadsheet>`+odsSheet("S", odsRows([]string{"A", "B"}))+`</office:spreadsheet>`+padding)}.data(t)
	}
	if _, err := bounded(t, &odsExtractor{}, sheets(padding)); err != nil {
		t.Errorf("workbook of 16 MiB: err = %v", err)
	}
	_, err := bounded(t, &odsExtractor{}, sheets(strings.Repeat(padding, 3)))
	var tableError *TableError
	if !errors.As(err, &tableError) || !strings.Contains(err.Error(), "the workbook is too large") {
		t.Errorf("workbook: err = %v", err)
	}
	var styles strings.Builder
	for i := range maxODFStyles + 1 {
		fmt.Fprintf(&styles, `<style:style style:name="s%d" style:family="paragraph"/>`, i)
	}
	if _, err := bounded(t, &odtExtractor{}, odt(t, styles.String(), "", `<text:p>Some text here.</text:p>`)); err == nil || !strings.Contains(err.Error(), "too many styles") {
		t.Errorf("styles: err = %v", err)
	}
}

func TestODSRepetitionsCountBeforeTheyAreKept(t *testing.T) {
	const huge = "1000000000"
	cell := func(attr, text string) string {
		return `<table:table-cell ` + attr + ` office:value-type="string"><text:p>` + text + `</text:p></table:table-cell>`
	}
	for name, test := range map[string]struct {
		sheet string
		want  string
	}{
		"a repeated cell":                 {`<table:table-row>` + cell(`table:number-columns-repeated="`+huge+`"`, "x") + `</table:table-row>`, "more than 16384 columns"},
		"a repeated row":                  {`<table:table-row table:number-rows-repeated="` + huge + `">` + cell("", "x") + `</table:table-row>`, "more than 1048576 rows"},
		"a repeated row of text":          {`<table:table-row table:number-rows-repeated="20000">` + cell("", strings.Repeat("t", 100)) + `</table:table-row>`, ErrContentTooLarge.Error()},
		"a block of cells":                {`<table:table-row table:number-rows-repeated="100">` + cell(`table:number-columns-repeated="1000"`, strings.Repeat("t", 10)) + `</table:table-row>`, ErrContentTooLarge.Error()},
		"spaces":                          {`<table:table-row><table:table-cell><text:p>a<text:s text:c="` + huge + `"/></text:p></table:table-cell></table:table-row>`, ErrContentTooLarge.Error()},
		"spaces in a paragraph of a cell": {`<table:table-row><table:table-cell><text:p>` + strings.Repeat(`a<text:s text:c="100000"/>`, 20) + `</text:p></table:table-cell></table:table-row>`, ErrContentTooLarge.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := ExtractODS(t.Context(), bytes.NewReader(ods(t, "", odsSheet("S", test.sheet))))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want one that says %q", err, test.want)
			}
		})
	}
}

func TestODSEmptyRepetitionsCostNothing(t *testing.T) {
	const huge = "1000000000"
	sheet := odsRows([]string{"Name", "Count"}, []string{"Alpha", "#1"}) +
		`<table:table-row table:number-rows-repeated="` + huge + `"><table:table-cell table:number-columns-repeated="` + huge + `"/></table:table-row>` +
		`<table:table-row table:number-rows-repeated="1000000"><table:table-cell table:number-columns-repeated="16384"><text:p>  </text:p></table:table-cell></table:table-row>`
	hidden := `<table:table-column table:number-columns-repeated="` + huge + `" table:visibility="collapse"/>`
	text, parts, err := readODS(t, ods(t, "", odsSheet("S", hidden+sheet)))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := domain.ParseSheets(text)
	if err != nil || len(tables) != 1 || len(tables[0].Rows) != 2 {
		t.Fatalf("tables = %v, err = %v", tables, err)
	}
	if parts.Columns != 2 {
		t.Errorf("hidden columns = %d, want the 2 with a value", parts.Columns)
	}
	if _, _, err := readODS(t, ods(t, "", odsSheet("S", `<table:table-row table:number-rows-repeated="`+huge+`"><table:table-cell table:number-columns-repeated="`+huge+`"/></table:table-row>`))); !errors.Is(err, ErrNoText) {
		t.Errorf("a sheet of empty repetitions: err = %v", err)
	}
}

func TestODSRepetitionsThatFitAreAllKept(t *testing.T) {
	sheet := odsRows([]string{"Name", "Count"}) +
		`<table:table-row table:number-rows-repeated="50"><table:table-cell office:value-type="string"><text:p>item</text:p></table:table-cell><table:table-cell office:value-type="float" office:value="7" table:number-columns-repeated="2"><text:p>7</text:p></table:table-cell></table:table-row>`
	text, _, err := readODS(t, ods(t, "", odsSheet("S", sheet)))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := domain.ParseSheets(text)
	if err != nil || len(tables) != 1 || len(tables[0].Rows) != 51 {
		t.Fatalf("rows = %d, err = %v", len(tables[0].Rows), err)
	}
}

func TestODSSheetsAreLimited(t *testing.T) {
	var book strings.Builder
	for i := range maxWorkbookSheets + 1 {
		book.WriteString(odsSheet(fmt.Sprint("S", i), odsRows([]string{"A", "B"}, []string{"x", "#1"})))
	}
	if _, _, err := readODS(t, ods(t, "", book.String())); err == nil || !strings.Contains(err.Error(), "more than 1000 sheets") {
		t.Errorf("err = %v", err)
	}
}

// TestODSStopsKeepingRowsAtTheLimit reads the cells directly: the tables are built from them only
// later, and refuse a text that is too large too, so the error alone does not show that a row that
// is repeated a million times was not kept a million times.
func TestODSStopsKeepingRowsAtTheLimit(t *testing.T) {
	const limit = 1000
	rows := `<table:table-row table:number-rows-repeated="1000000"><table:table-cell table:number-columns-repeated="3" office:value-type="string"><text:p>x</text:p></table:table-cell></table:table-row>`
	p, err := openODF(t.Context(), ods(t, "", odsSheet("S", rows)), FileTypeODS)
	if err != nil {
		t.Fatal(err)
	}
	reader := odsReader{limit: limit}
	reader.styleReader.styles, reader.body, reader.first = &p.styles, &reader, 4
	err = p.readPart(t.Context(), odfContentPart, odfNSOffice, "document-content", maxODSContentBytes, reader.visit)
	if !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("err = %v, want ErrContentTooLarge", err)
	}
	if kept := len(reader.sheet.rows); kept > limit/6 {
		t.Errorf("%d rows are kept for a limit of %d bytes", kept, limit)
	}
}
