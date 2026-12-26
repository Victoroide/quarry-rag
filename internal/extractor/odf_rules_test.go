package extractor_test

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// rulesLetter has numbered headings, a list, a table, a note, text in a frame and hidden text.
func rulesLetter(t *testing.T) []byte {
	automatic := `<style:style style:name="Hidden" style:family="text"><style:text-properties text:display="none"/></style:style>` +
		`<text:list-style style:name="Numbers"><text:list-level-style-number text:level="1" style:num-format="1" style:num-suffix="."/>` +
		`<text:list-level-style-number text:level="2" style:num-format="a" style:num-suffix=")"/></text:list-style>`
	body := `<office:text><text:h text:outline-level="1">Opening hours</text:h>` +
		`<text:p>The <text:span text:style-name="Hidden">secret </text:span>archive opens at <text:s text:c="2"/>10:00.<text:note text:note-class="footnote"><text:note-body><text:p>Closed in August.</text:p></text:note-body></text:note></text:p>` +
		`<text:list text:style-name="Numbers"><text:list-item><text:p>Bring a pass</text:p><text:list><text:list-item><text:p>Or a letter</text:p></text:list-item></text:list></text:list-item></text:list>` +
		`<table:table><table:table-row><table:table-cell><text:p>North</text:p></table:table-cell><table:table-cell><text:p>06:00</text:p></table:table-cell></table:table-row></table:table>` +
		`<text:p>Map<draw:frame><draw:text-box><text:p>Entrance on the left.</text:p></draw:text-box></draw:frame></text:p></office:text>`
	return testutil.OpenDocument(t, testutil.ODTMimetype, automatic, body)
}

// rulesSheets has titles, names in two rows, a merged cell, a hidden row and sheet, and repeated cells.
func rulesSheets(t *testing.T) []byte {
	automatic := `<style:style style:name="Gone" style:family="table"><style:table-properties table:display="false"/></style:style>`
	text := func(s string) string {
		return `<table:table-cell office:value-type="string"><text:p>` + s + `</text:p></table:table-cell>`
	}
	number := func(s string) string {
		return `<table:table-cell office:value-type="float" office:value="` + s + `"><text:p>` + s + `</text:p></table:table-cell>`
	}
	row := func(cells ...string) string {
		return `<table:table-row>` + strings.Join(cells, "") + `</table:table-row>`
	}
	body := `<office:spreadsheet><table:table table:name="Schools">` +
		row(text("Schools by district")) +
		`<table:table-row><table:table-cell table:number-columns-spanned="2" office:value-type="string"><text:p>District</text:p></table:table-cell><table:covered-table-cell/>` + text("Note") + `</table:table-row>` +
		row(text("North"), number("12"), text("a | b")) +
		`<table:table-row table:visibility="collapse">` + text("South") + number("16") + text("hidden") + `</table:table-row>` +
		`<table:table-row table:number-rows-repeated="2">` + text("East") + `<table:table-cell table:number-columns-repeated="2" office:value-type="float" office:value="7"><text:p>7</text:p></table:table-cell></table:table-row>` +
		`</table:table><table:table table:name="Old" table:style-name="Gone">` + row(text("Left"), number("1")) + `</table:table></office:spreadsheet>`
	return testutil.OpenDocument(t, testutil.ODSMimetype, automatic, body)
}
