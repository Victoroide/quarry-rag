package testutil

import (
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

// XLSXBook is a workbook as a test writes it. Each sheet is the content of its worksheet element.
type XLSXBook struct {
	Strict  bool
	Setting string   // The attributes of workbookPr.
	Calc    string   // The attributes of calcPr.
	Styles  string   // The content of styleSheet.
	Shared  string   // The content of sst.
	Names   []string // Of the sheets, S1 and so on without them.
	States  []string
	Sheets  []string
	Last    [2]string // The kind and the target of the relation of the last sheet, if it is another one.
}

// Data returns the file of the workbook.
func (b XLSXBook) Data(t testing.TB) []byte {
	t.Helper()
	main, office := wordprocessingml.Spreadsheet, wordprocessingml.OfficeRelationships
	if b.Strict {
		main, office = wordprocessingml.StrictSpreadsheet, wordprocessingml.StrictOfficeRelationships
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	part := func(name, root, content string) {
		w, err := zw.Create(name)
		if err == nil {
			_, err = fmt.Fprintf(w, `<%s xmlns="%s" xmlns:r="%s">%s</%[1]s>`, root, main, office, content)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	links := func(name string, relations ...string) {
		w, err := zw.Create(name)
		if err == nil {
			_, err = fmt.Fprintf(w, `<Relationships xmlns="%s">%s</Relationships>`, wordprocessingml.PackageRelationships, strings.Join(relations, ""))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	link := func(id, kind, target string) string {
		return `<Relationship Id="` + id + `" Type="` + office + "/" + kind + `" Target="` + target + `"/>`
	}
	links("_rels/.rels", link("r1", "officeDocument", "xl/workbook.xml"))
	relations := []string{link("st", "styles", "styles.xml"), link("sh", "sharedStrings", "sharedStrings.xml")}
	var list strings.Builder
	for i, content := range b.Sheets {
		state := "visible"
		if i < len(b.States) {
			state = b.States[i]
		}
		name := fmt.Sprintf("S%d", i+1)
		if i < len(b.Names) {
			name = b.Names[i]
		}
		fmt.Fprintf(&list, `<sheet name="%s" sheetId="%d" state="%s" r:id="s%[2]d"/>`, name, i+1, state)
		relations = append(relations, link(fmt.Sprintf("s%d", i+1), "worksheet", fmt.Sprintf("worksheets/sheet%d.xml", i+1)))
		part(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), "worksheet", content)
	}
	if b.Last[0] != "" {
		relations[len(relations)-1] = link(fmt.Sprintf("s%d", len(b.Sheets)), b.Last[0], b.Last[1])
	}
	links("xl/_rels/workbook.xml.rels", relations...)
	part("xl/workbook.xml", "workbook", `<workbookPr `+b.Setting+`/><sheets>`+list.String()+`</sheets><calcPr `+b.Calc+`/>`)
	part("xl/styles.xml", "styleSheet", b.Styles)
	part("xl/sharedStrings.xml", "sst", b.Shared)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// XLSXRows writes rows of cells from A1. A cell that starts with # is a number, and nil is an empty row.
func XLSXRows(rows ...[]string) string {
	var b strings.Builder
	b.WriteString("<sheetData>")
	for r, cells := range rows {
		fmt.Fprintf(&b, `<row r="%d">`, r+1)
		for c, cell := range cells {
			ref := fmt.Sprintf("%c%d", 'A'+c, r+1)
			if number, ok := strings.CutPrefix(cell, "#"); ok {
				fmt.Fprintf(&b, `<c r="%s"><v>%s</v></c>`, ref, number)
			} else if cell != "" {
				fmt.Fprintf(&b, `<c r="%s" t="inlineStr"><is><t>%s</t></is></c>`, ref, cell)
			}
		}
		b.WriteString("</row>")
	}
	return b.String() + "</sheetData>"
}

// XLSXMerged writes the merged areas of a sheet, which stand behind its rows.
func XLSXMerged(refs ...string) string {
	var b strings.Builder
	for _, ref := range refs {
		fmt.Fprintf(&b, `<mergeCell ref="%s"/>`, ref)
	}
	return "<mergeCells>" + b.String() + "</mergeCells>"
}
