package extractor

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

const (
	// maxCellUnits is how many UTF-16 units a cell can hold in Excel.
	maxCellUnits = 32767
	// maxSheetDigits is how many digits of a number a sheet keeps.
	maxSheetDigits = 15

	spreadsheetContentType = "application/vnd.openxmlformats-officedocument.spreadsheetml."
)

// WorkbookFile writes the stored text of a workbook as an .xlsx file from which the extractor
// reads the same text again. An error says why there is no such file, without any content.
// Equal texts give equal files.
func WorkbookFile(ctx context.Context, text string) ([]byte, error) {
	if len(text) > domain.MaxContentBytes {
		return nil, ErrContentTooLarge
	}
	tables, err := domain.ParseSheets(text)
	if err != nil || domain.FormatSheets(tables) != text {
		return nil, errors.New("the stored text is not that of a workbook")
	}
	var sheets [][]domain.SheetTable
	for _, group := range groupTables(tables) {
		if len(group) == 1 || areDivided(ctx, group) {
			sheets = append(sheets, group)
			continue
		}
		for i := range group {
			sheets = append(sheets, group[i:i+1])
		}
	}
	return checkedWorkbook(ctx, sheets, tables)
}

// areDivided reports whether the reader divides one sheet into these tables again. It does not
// if a later one has no number below its names, as in two lists of dates.
func areDivided(ctx context.Context, group []domain.SheetTable) bool {
	alone := slices.Clone(group)
	for i := 1; i < len(alone); i++ {
		alone[i].Name = fmt.Sprintf("%s (%d)", alone[0].Name, i+1) // Without the names of other sheets.
	}
	_, err := checkedWorkbook(ctx, [][]domain.SheetTable{alone}, alone)
	return err == nil
}

// checkedWorkbook writes the sheets and reads them again, which has to give the tables.
func checkedWorkbook(ctx context.Context, sheets [][]domain.SheetTable, tables []domain.SheetTable) ([]byte, error) {
	data, err := writeWorkbook(sheets)
	if err != nil {
		return nil, err
	}
	again, _, err := workbookText(ctx, data, domain.MaxContentBytes)
	if err != nil {
		return nil, fmt.Errorf("the file could not be read again: %w", err)
	}
	if again != domain.FormatSheets(tables) {
		return nil, errors.New(firstChange(tables, again))
	}
	return data, nil
}

// firstChange names the first table that is another one in the text of the written file.
func firstChange(tables []domain.SheetTable, again string) string {
	read, _ := domain.ParseSheets(again)
	at := 0
	for at < min(len(tables), len(read)) && domain.FormatSheets(tables[at:at+1]) == domain.FormatSheets(read[at:at+1]) {
		at++
	}
	return fmt.Sprintf("table %d of %d would not be read again as it is stored", min(at+1, len(tables)), len(tables))
}

// groupTables puts the tables of one sheet together again. The reader numbers the later ones,
// as in "Prices (2)".
func groupTables(tables []domain.SheetTable) [][]domain.SheetTable {
	var sheets [][]domain.SheetTable
	last := 1
	for _, table := range tables {
		if len(sheets) > 0 {
			sheet := &sheets[len(sheets)-1]
			if number := laterTable((*sheet)[0].Name, table.Name); number > last {
				*sheet, last = append(*sheet, table), number
				continue
			}
		}
		sheets, last = append(sheets, []domain.SheetTable{table}), 1
	}
	return sheets
}

// laterTable returns the number of a table that is not the first one of its sheet, or 0.
func laterTable(sheet, name string) int {
	digits, ok := strings.CutPrefix(name, sheet+" (")
	digits, closed := strings.CutSuffix(digits, ")")
	number, err := strconv.Atoi(digits)
	if !ok || !closed || err != nil || strconv.Itoa(number) != digits {
		return 0
	}
	return number
}

// writeWorkbook writes one sheet for each group of tables.
func writeWorkbook(sheets [][]domain.SheetTable) ([]byte, error) {
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	part := func(name, content string) error {
		w, err := zw.Create(name) // Without a time, so that equal texts give equal files.
		if err == nil {
			_, err = w.Write([]byte(xml.Header + content))
		}
		return err
	}
	var list, links, types strings.Builder
	for i, tables := range sheets {
		rows, err := sheetXML(tables)
		if err != nil {
			return nil, err
		}
		id := i + 1
		var name strings.Builder
		_ = xml.EscapeText(&name, []byte(tables[0].Name)) // The reader takes _xHHHH_ in a name as it stands.
		fmt.Fprintf(&list, `<sheet name="%s" sheetId="%d" r:id="s%[2]d"/>`, name.String(), id)
		fmt.Fprintf(&links, `<Relationship Id="s%d" Type="%s/worksheet" Target="worksheets/sheet%[1]d.xml"/>`, id, wordprocessingml.OfficeRelationships)
		fmt.Fprintf(&types, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="%sworksheet+xml"/>`, id, spreadsheetContentType)
		if err := part(fmt.Sprintf("xl/worksheets/sheet%d.xml", id), rows); err != nil {
			return nil, err
		}
	}
	for _, p := range [][2]string{
		{"[Content_Types].xml", `<Types xmlns="` + wordprocessingml.PackageContentTypes + `"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/xl/workbook.xml" ContentType="` + spreadsheetContentType + `sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="` + spreadsheetContentType + `styles+xml"/>` + types.String() + `</Types>`},
		{"_rels/.rels", `<Relationships xmlns="` + wordprocessingml.PackageRelationships + `"><Relationship Id="r1" Type="` + wordprocessingml.OfficeRelationships + `/officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", `<workbook xmlns="` + wordprocessingml.Spreadsheet + `" xmlns:r="` + wordprocessingml.OfficeRelationships + `"><sheets>` + list.String() + `</sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<Relationships xmlns="` + wordprocessingml.PackageRelationships + `">` + links.String() + `<Relationship Id="styles" Type="` + wordprocessingml.OfficeRelationships + `/styles" Target="styles.xml"/></Relationships>`},
		{"xl/styles.xml", numberStyles()},
	} {
		if err := part(p[0], p[1]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// numberStyles has a style for each count of decimals, because the general format rounds what it
// shows. Style 0 is the general one, and style n shows n-1 decimals.
func numberStyles() string {
	var formats, styles strings.Builder
	for decimals := range maxSheetDigits {
		code := "0"
		if decimals > 0 {
			code += "." + strings.Repeat("0", decimals)
		}
		const firstCustomFormat = 164
		fmt.Fprintf(&formats, `<numFmt numFmtId="%d" formatCode="%s"/>`, firstCustomFormat+decimals, code)
		fmt.Fprintf(&styles, `<xf numFmtId="%d" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/>`, firstCustomFormat+decimals)
	}
	return `<styleSheet xmlns="` + wordprocessingml.Spreadsheet + `"><numFmts count="` + strconv.Itoa(maxSheetDigits) + `">` + formats.String() +
		`</numFmts><fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts><fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills><borders count="1"><border/></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="` +
		strconv.Itoa(maxSheetDigits+1) + `"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` + styles.String() + `</cellXfs><cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`
}

// sheetXML writes the tables of a sheet below each other, with an empty row between them. A line
// above a table has one cell, and names of columns are always texts.
func sheetXML(tables []domain.SheetTable) (string, error) {
	var b strings.Builder
	// The columns are wide enough for every number, which would show as ##### otherwise.
	b.WriteString(`<worksheet xmlns="` + wordprocessingml.Spreadsheet + `"><sheetFormatPr defaultColWidth="20" defaultRowHeight="15"/><sheetData>`)
	number := 0
	row := func(cells []string, first int, names bool) error {
		number++
		fmt.Fprintf(&b, `<row r="%d">`, number)
		for i, cell := range cells {
			if cell == "" {
				continue
			}
			ref := columnLetters(first+i) + strconv.Itoa(number)
			if decimals, ok := numberDecimals(cell); ok && !names {
				fmt.Fprintf(&b, `<c r="%s" s="%d"><v>%s</v></c>`, ref, decimals+1, cell)
				continue
			}
			if len(cell) > maxCellUnits && len(utf16.Encode([]rune(cell))) > maxCellUnits {
				return fmt.Errorf("a cell has more than %d characters, which Excel does not take", maxCellUnits)
			}
			fmt.Fprintf(&b, `<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, cellXML(cell))
		}
		b.WriteString("</row>")
		return nil
	}
	for i, table := range tables {
		if i > 0 {
			number++
		}
		for j, title := range table.Titles {
			first := 1
			if len(table.Rows) == 0 {
				first += j % 2 // Lines in one column alone would be a table with one column.
			}
			if err := row([]string{title}, first, true); err != nil {
				return "", err
			}
		}
		for j, cells := range table.Rows {
			if err := row(cells, 1, j == 0); err != nil {
				return "", err
			}
		}
	}
	return b.String() + "</sheetData></worksheet>", nil
}

// numberDecimals reports whether a sheet shows a number with exactly these characters and gives
// them back, and how many decimals it has.
func numberDecimals(text string) (int, bool) {
	whole, decimals, _ := strings.Cut(strings.TrimPrefix(text, "-"), ".")
	if len(whole)+len(decimals) > maxSheetDigits || strings.Trim(whole+decimals, "0123456789") != "" {
		return 0, false
	}
	number, err := strconv.ParseFloat(text, 64)
	return len(decimals), err == nil && decimalText(number, 0) == text
}

// cellXML escapes a text. The format reads _xHHHH_ as one character, so its first character is
// escaped too. Another "_x", as in "max_x", stays, because some programs do not decode escapes.
func cellXML(text string) string {
	var b strings.Builder
	for {
		at := strings.Index(text, "_x")
		if at < 0 {
			break
		}
		_ = xml.EscapeText(&b, []byte(text[:at]))
		if text = text[at:]; len(text) >= 7 && text[6] == '_' && strings.Trim(text[2:6], "0123456789abcdefABCDEF") == "" {
			b.WriteString("_x005F")
		}
		b.WriteString("_x")
		text = text[2:]
	}
	_ = xml.EscapeText(&b, []byte(text))
	return b.String()
}

func columnLetters(column int) string {
	letters := ""
	for ; column > 0; column = (column - 1) / 26 {
		letters = string(rune('A'+(column-1)%26)) + letters
	}
	return letters
}
