package extractor

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// FuzzODTBody changes the markup of the body and of the styles of a text. A changed package
// would rarely pass the checksum of its parts.
func FuzzODTBody(f *testing.F) {
	for _, seed := range []struct{ styles, body string }{
		{"", `<text:h text:outline-level="1">Intro</text:h><text:p>Some <text:span text:style-name="Hide">hidden</text:span> text.</text:p>`},
		{odtListStyles, `<text:list text:style-name="Numbers"><text:list-item><text:p>One</text:p><text:list><text:list-item><text:p>Sub</text:p></text:list-item></text:list></text:list-item></text:list>`},
		{"", `<text:list><text:list-item><text:list text:style-name="Numbers" text:continue-numbering="true"><text:list-item><text:h text:outline-level="2">x</text:h></text:list-item></text:list></text:list-item></text:list>`},
		{"", `<text:p>a<text:s text:c="999999999999999999"/></text:p><table:table><table:table-row table:number-rows-repeated="9"><table:table-cell><table:table><table:table-row table:number-rows-repeated="9"><table:table-cell><text:p>x</text:p></table:table-cell></table:table-row></table:table></table:table-cell></table:table-row></table:table>`},
		{"", `<table:table><table:table-row table:number-rows-repeated="3"><table:table-cell table:number-columns-repeated="2"><text:p>a</text:p></table:table-cell></table:table-row></table:table>`},
		{"", `<text:p>Note<text:note text:note-class="footnote"><text:note-body><text:p>Foot.</text:p></text:note-body></text:note><text:s text:c="3"/></text:p>`},
		{"", `<text:p>Frame<draw:frame><draw:text-box><text:p>Boxed.</text:p></draw:text-box></draw:frame></text:p><office:annotation><text:p>Comment.</text:p></office:annotation>`},
		{"", `<text:list text:style-name="Numbers"><text:list-item><draw:frame><draw:text-box><text:p>x</text:p></draw:text-box></draw:frame><text:list><text:list-item><text:p>y</text:p></text:list-item></text:list></text:list-item></text:list><loext:other><text:p>z</text:p></loext:other>`},
		{`<style:style style:name="Hide" style:family="text"><style:text-properties text:display="none"/></style:style>`, `<text:section text:display="none"><text:p>x</text:p></text:section><text:p text:style-name="Hide">y</text:p>`},
	} {
		f.Add(seed.styles, seed.body)
	}
	f.Fuzz(func(t *testing.T, automatic, body string) {
		if len(automatic) > 16<<10 || len(body) > 64<<10 || strings.Contains(body, "</office:text") || strings.Contains(automatic, "</office:automatic-styles") {
			t.Skip()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		text, err := (&odtExtractor{}).Extract(ctx, bytes.NewReader(odt(t, automatic, odtListStyles, body)))
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("extraction took 5 seconds")
		}
		if err != nil {
			return
		}
		if !utf8.ValidString(text) && utf8.ValidString(body) || strings.ContainsRune(text, 0) || len(text) > domain.MaxContentBytes {
			t.Fatalf("invalid or excessive text of %d bytes", len(text))
		}
	})
}

// FuzzODSSheet changes the markup of a sheet. The stored text has to be one that
// domain.ParseSheets reads again, with the same result.
func FuzzODSSheet(f *testing.F) {
	for _, sheet := range []string{
		odsRows([]string{"Title"}, []string{"Group", "", "Name"}, []string{"a", "b", "c"}, []string{"x", "#1", "#2"}),
		odsRows([]string{"Year", "Firms"}, []string{"#2013", "#5"}, nil, []string{"Table 2"}, []string{"Type", "Staff"}, []string{"Broker", "#7"}),
		odsRows([]string{"{2,1}Group", "~", "Name"}, []string{"a", "b", "c"}, []string{"x", "#1", "#2"}),
		`<table:table-column table:number-columns-repeated="3" table:visibility="collapse"/><table:table-row table:number-rows-repeated="2" table:visibility="collapse"><table:table-cell table:number-columns-repeated="2" office:value-type="string"><text:p>r</text:p></table:table-cell></table:table-row>`,
		`<table:table-row><table:table-cell office:value-type="float" office:value="1"/><table:table-cell office:value-type="string" calcext:value-type="error"><text:p>#N/A<text:s text:c="2"/><office:annotation><text:p>c</text:p></office:annotation></text:p></table:table-cell></table:table-row>`,
	} {
		f.Add(sheet)
	}
	f.Fuzz(func(t *testing.T, sheet string) {
		if len(sheet) > 64<<10 || strings.Contains(sheet, "</table:table>") {
			t.Skip()
		}
		book := odsSheet("S1", sheet) + odsSheet("S2", odsRows([]string{"Last", "Sheet"}, []string{"a", "#1"}))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		text, _, err := ExtractODS(ctx, bytes.NewReader(ods(t, `<style:style style:name="ro1" style:family="table-row"><style:table-row-properties style:row-height="0cm"/></style:style>`, book)))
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
		for _, table := range tables {
			for _, row := range table.Rows {
				if len(row) != len(table.Rows[0]) {
					t.Fatalf("a row of %q has %d cells for %d names", table.Name, len(row), len(table.Rows[0]))
				}
			}
		}
	})
}
