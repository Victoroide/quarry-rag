package extractor

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// FileTypeODS is a workbook of OpenDocument.
const FileTypeODS FileType = "ods"

// odsCacheStyle is the style that programs give a table with the last values of another file.
const odsCacheStyle = "ta_extref"

type odsExtractor struct{}

func (e *odsExtractor) Type() FileType { return FileTypeODS }

// Extract returns the tables of all visible sheets as the text of domain.FormatSheets.
func (e *odsExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	text, _, err := ExtractODS(ctx, r)
	return text, err
}

// ExtractSheets is ExtractWorkbook for a workbook of the type ft: xlsx or ods.
func ExtractSheets(ctx context.Context, ft FileType, r io.Reader) (string, domain.HiddenParts, error) {
	if ft == FileTypeODS {
		return ExtractODS(ctx, r)
	}
	return ExtractWorkbook(ctx, r)
}

// ExtractODS is Extract with the count of what the workbook hides.
func ExtractODS(ctx context.Context, r io.Reader) (string, domain.HiddenParts, error) {
	data, err := readSource(ctx, r)
	if err != nil {
		return "", domain.HiddenParts{}, fmt.Errorf("extractor: ods: read: %w", err)
	}
	text, hidden, err := odsText(ctx, data, domain.MaxContentBytes)
	if err != nil {
		return "", domain.HiddenParts{}, fmt.Errorf("extractor: ods: %w", err)
	}
	return text, hidden, nil
}

func odsText(ctx context.Context, data []byte, limit int) (string, domain.HiddenParts, error) {
	p, err := openODF(ctx, data, FileTypeODS)
	if err != nil {
		return "", domain.HiddenParts{}, err
	}
	if part, _ := p.pkg.part(odfContentPart); part != nil && part.UncompressedSize64 > maxODSContentBytes {
		return "", domain.HiddenParts{}, &TableError{fmt.Sprintf("%s is too large: unpacked, its content can have %d MiB; divide it, or clear the formats of empty cells",
			theWorkbook, maxODSContentBytes>>20)}
	}
	reader := odsReader{limit: limit}
	reader.styleReader.styles, reader.body, reader.first = &p.styles, &reader, 4
	err = p.readPart(ctx, odfContentPart, odfNSOffice, "document-content", maxODSContentBytes, reader.visit)
	if err != nil {
		return "", domain.HiddenParts{}, err
	}
	text, err := reader.book.text(limit)
	if err != nil {
		return "", domain.HiddenParts{}, err
	}
	return text, reader.book.hidden, nil
}

// odsReader collects the cells of the visible sheets of the content of a workbook, in
// the form that the reader of Excel files gives them.
type odsReader struct {
	odfWalk
	limit   int
	bytes   int // The text of all cells.
	book    workbook
	entries int
	names   map[string]bool
	tab     int // The position among the visible sheets, from 1.
	spaces  int // What all text:s elements asked for.

	sheet    *sheet
	hidden   []bool // The columns up to the last one with a setting, by their number.
	column   int    // The columns that the cells of the open row have used.
	rowsDone int    // The rows before the open one, with their repetitions.
	row      odsRow
	cell     odsCell

	sheetDepth, rowDepth, cellDepth, textDepth int
}

type odsRow struct {
	repeat int
	hides  bool
	cells  []sheetCell
	size   int         // The bytes of the cells that the limit counts.
	areas  []cellRange // Of the cells, with their rows from the first of the row.
}

type odsCell struct {
	odfLine
	repeat, first int
	columns, rows int // Spanned, or 1.
	kind, calc    string
	paragraphs    int
	bytes         int    // Of the text that the cell has written, before it is kept.
	stored        string // The value of the cell in the form of a workbook, or none.
	named         string // What the cell names, for a program that wrote no text.
}

func (r *odsReader) characters(data []byte) error {
	if r.textDepth == 0 {
		return nil
	}
	return r.cell.characters(data)
}

// reserve counts the bytes that the open cell is going to hold.
func (r *odsReader) reserve(n int) error {
	if n > r.limit || r.bytes+r.cell.bytes+n > r.limit { // The first before the sum could wrap around.
		return ErrContentTooLarge
	}
	r.cell.bytes += n
	return nil
}

func (r *odsReader) start(element xml.StartElement, depth int) error {
	switch {
	case r.textDepth != 0:
		return r.startInline(element, depth)
	case r.cellDepth != 0:
		if !isText(element.Name, "p") {
			return r.leave(depth)
		}
		r.textDepth, r.cell.space = depth, true
		r.cell.paragraphs++
		if r.cell.paragraphs > 1 {
			return r.cell.write("\n", true)
		}
		return nil
	case r.rowDepth != 0:
		return r.startCell(element, depth)
	case r.sheet != nil:
		return r.startSheetPart(element, depth)
	case depth == 4 && element.Name == xml.Name{Space: odfNSTable, Local: "table"}:
		return r.startSheet(element, depth)
	}
	return r.leave(depth) // Names, ranges and settings of the workbook.
}

func (r *odsReader) startSheet(element xml.StartElement, depth int) error {
	styleName := odfAttr(element, odfNSTable, "style-name")
	if styleName == odsCacheStyle {
		return r.leave(depth) // No sheet of this workbook.
	}
	name, err := checkedSheetName(r.entries, odfAttr(element, odfNSTable, "name"))
	if err != nil {
		return err
	}
	r.entries++
	if style := r.styleReader.styles.find("table", styleName); style != nil && style.noDisplay {
		r.book.hidden.Sheets++
		return r.leave(depth)
	}
	r.tab++
	if r.names[name] {
		return &TableError{fmt.Sprintf("sheet %d has the name of another sheet; rename it", r.tab)}
	}
	if r.names == nil {
		r.names = make(map[string]bool)
	}
	r.names[name] = true
	r.sheet, r.sheetDepth = &sheet{name: name}, depth
	r.hidden, r.column, r.rowsDone = nil, 0, 0
	return nil
}

// startSheetPart reads the children of a sheet: rows and columns, which can stand in groups.
func (r *odsReader) startSheetPart(element xml.StartElement, depth int) error {
	if element.Name.Space != odfNSTable {
		return r.leave(depth)
	}
	switch element.Name.Local {
	case "table-row":
		repeat := odfCount(odfAttr(element, odfNSTable, "number-rows-repeated"))
		r.row = odsRow{repeat: repeat, hides: r.hides(element, "table-row")}
		r.rowDepth, r.column = depth, 0
	case "table-column":
		r.addColumns(element)
		return r.leave(depth)
	case "table-header-rows", "table-rows", "table-row-group", "table-columns", "table-header-columns", "table-column-group":
	default:
		return r.leave(depth) // Shapes and the like.
	}
	return nil
}

// hides reports whether a row or a column is marked as hidden, or has a height or width of 0.
func (r *odsReader) hides(element xml.StartElement, family string) bool {
	switch odfAttr(element, odfNSTable, "visibility") {
	case "collapse", "filter":
		return true
	}
	style := r.styleReader.styles.find(family, odfAttr(element, odfNSTable, "style-name"))
	return style != nil && style.zeroLength
}

// addColumns notes whether the next columns are hidden. A column keeps its first setting.
func (r *odsReader) addColumns(element xml.StartElement) {
	repeat := odfCount(odfAttr(element, odfNSTable, "number-columns-repeated"))
	hides := r.hides(element, "table-column")
	first := satAdd(r.column, 1)
	r.column = satAdd(r.column, repeat)
	for column := len(r.hidden); column <= min(r.column, maxSheetColumns); column++ {
		r.hidden = append(r.hidden, hides && column >= first)
	}
}

// satAdd adds without overflow: positions beyond what the format has are all the same.
func satAdd(a, b int) int {
	return min(a+min(b, 1<<30), 1<<30)
}

func (r *odsReader) startCell(element xml.StartElement, depth int) error {
	if element.Name.Space != odfNSTable {
		return r.leave(depth)
	}
	repeat := odfCount(odfAttr(element, odfNSTable, "number-columns-repeated"))
	switch element.Name.Local {
	case "covered-table-cell": // No program shows what an area covers.
		r.column = satAdd(r.column, repeat)
		return r.leave(depth)
	case "table-cell":
		r.cell = odsCell{
			odfLine: newLine(r, &r.spaces),
			repeat:  repeat,
			first:   satAdd(r.column, 1),
			columns: min(odfCount(odfAttr(element, odfNSTable, "number-columns-spanned")), maxSheetColumns),
			rows:    min(odfCount(odfAttr(element, odfNSTable, "number-rows-spanned")), maxSheetRows),
			kind:    odfAttr(element, odfNSOffice, "value-type"),
			calc:    odfAttr(element, odfNSCalcExt, "value-type"),
			stored:  storedValue(element),
			named:   cellValue(element),
		}
		r.column = satAdd(r.column, repeat)
		r.cellDepth = depth
		return nil
	}
	return r.leave(depth)
}

// cellValue is the value that a cell names when it shows no text: the program shows the
// value, and a person who made the file by hand may have written only the value.
func cellValue(element xml.StartElement) string {
	for _, name := range []string{"string-value", "value", "date-value", "time-value", "boolean-value"} {
		value := strings.Map(noOtherControl, odfAttr(element, odfNSOffice, name))
		if strings.TrimSpace(value) == "" {
			continue
		}
		if name == "boolean-value" {
			value = strings.ToUpper(value)
		}
		return value
	}
	return ""
}

// storedValue writes the value of a cell as a workbook writes it: a number in its general
// form, a share with its percent sign, a day as 2024-03-01, a time as 13:45:00, and a
// truth as TRUE or FALSE. A text has its value only where the program shows it in another way,
// and a cell without a usable value has none.
func storedValue(element xml.StartElement) string {
	value := func(name string) string {
		return strings.TrimSpace(strings.Map(noOtherControl, odfAttr(element, odfNSOffice, name)))
	}
	switch odfAttr(element, odfNSOffice, "value-type") {
	case "string":
		return cellValue(element)
	case "float", "currency", "percentage":
		number, err := strconv.ParseFloat(value("value"), 64)
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
			return ""
		}
		if odfAttr(element, odfNSOffice, "value-type") == "percentage" {
			return decimalText(number, 2) + "%"
		}
		return decimalText(number, 0)
	case "date":
		if date := value("date-value"); date != "" {
			return odfDate(date)
		}
	case "time":
		if clock, ok := odfDuration(value("time-value")); ok {
			return clock
		}
	case "boolean":
		switch value("boolean-value") {
		case "true":
			return "TRUE"
		case "false":
			return "FALSE"
		}
	}
	return ""
}

// odfDate writes a day or a moment as a workbook does, with the seconds rounded and not cut. A
// date in another form stays as it is written.
func odfDate(value string) string {
	for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05.999999999Z07:00"} {
		if at, err := time.Parse(layout, value); err == nil {
			return isoDate(at.Round(time.Second).Format("2006-01-02T15:04:05"))
		}
	}
	return isoDate(value)
}

// odfDuration writes a time such as PT36H00M05S as 36:00:05. A time that has no such form is none.
func odfDuration(value string) (string, bool) {
	sign := ""
	if rest, ok := strings.CutPrefix(value, "-"); ok {
		sign, value = "-", rest
	}
	rest, ok := strings.CutPrefix(value, "PT")
	if !ok || rest == "" {
		return "", false
	}
	var parts [3]float64
	for _, unit := range []struct {
		mark  string
		index int
	}{{"H", 0}, {"M", 1}, {"S", 2}} {
		before, after, found := strings.Cut(rest, unit.mark)
		if !found {
			continue
		}
		number, err := strconv.ParseFloat(before, 64)
		if err != nil || math.IsNaN(number) || number < 0 || number > lastSerial*daySeconds {
			return "", false
		}
		parts[unit.index], rest = number, after
	}
	if rest != "" {
		return "", false
	}
	seconds := int64(math.Round(parts[0]*3600 + parts[1]*60 + parts[2]))
	return fmt.Sprintf("%s%02d:%02d:%02d", sign, seconds/3600, seconds/60%60, seconds%60), true
}

// startInline reads the elements inside a paragraph of a cell.
func (r *odsReader) startInline(element xml.StartElement, depth int) error {
	if element.Name.Space != odfNSText || r.styleReader.styles.hides(element) {
		return r.leave(depth) // Comments, pictures and what the file hides.
	}
	return r.cell.element(element)
}

func (r *odsReader) end(depth int) error {
	switch depth {
	case r.textDepth:
		r.textDepth = 0
	case r.cellDepth:
		r.cellDepth = 0
		return r.closeCell()
	case r.rowDepth:
		r.rowDepth = 0
		return r.closeRow()
	case r.sheetDepth:
		r.sheetDepth = 0
		r.book.add(*r.sheet, r.hidden)
		r.sheet = nil
	}
	return nil
}

// text is what the open cell keeps: its value in the form that a workbook keeps it. Where no
// usable value stands, it is the text as a program shows it, or else what the cell names.
func (c *odsCell) text() string {
	shown := strings.Map(noOtherControl, c.String())
	switch {
	case strings.TrimSpace(shown) == "":
		return cmp.Or(c.stored, c.named)
	case c.stored == "", c.showsMore(shown):
		return shown
	}
	return c.stored
}

// showsMore reports whether a cell shows what its number does not have: the error of a formula,
// which some programs save as the number 0, or zeros in front, as in 01067.
func (c *odsCell) showsMore(shown string) bool {
	isError := strings.HasPrefix(shown, "#") || strings.HasPrefix(shown, "Err")
	return isError && strings.Trim(c.stored, "0%") == "" ||
		strings.Trim(shown, "0123456789") == "" && strings.TrimLeft(shown, "0") == c.stored
}

// isNumber also holds for what stands in the place of a number: an error, true or false, a
// date, or a mark such as a dash.
func (c *odsCell) isNumber(text string) bool {
	switch c.kind {
	case "float", "percentage", "currency", "date", "time", "boolean":
		return true
	}
	return c.calc == "error" || strings.Trim(text, "-–—.… ") == ""
}

// closeCell keeps the cell, once for every repetition. Each repetition counts toward the
// limit of the text before it is kept, and a cell without text costs nothing.
func (r *odsReader) closeCell() error {
	text := r.cell.text()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	number := r.cell.isNumber(text)
	for i := range r.cell.repeat {
		column := r.cell.first + i
		if column > maxSheetColumns {
			return r.refuse(fmt.Sprintf("more than %d columns", maxSheetColumns))
		}
		if r.bytes += len(text) + 1; r.bytes > r.limit {
			return ErrContentTooLarge
		}
		r.row.size += len(text) + 1
		cell := sheetCell{column: column, text: text, number: number}
		r.row.cells = append(r.row.cells, cell)
		if r.cell.columns > 1 || r.cell.rows > 1 {
			r.row.areas = append(r.row.areas, cellRange{
				firstRow: 0, firstColumn: column, lastRow: r.cell.rows - 1,
				lastColumn: min(satAdd(column, r.cell.columns-1), maxSheetColumns),
			})
		}
	}
	return nil
}

// closeRow keeps the row, once for every repetition. A row without text only counts.
func (r *odsReader) closeRow() error {
	first := satAdd(r.rowsDone, 1)
	r.rowsDone = satAdd(r.rowsDone, r.row.repeat)
	if len(r.row.cells) == 0 {
		return nil
	}
	if r.rowsDone > maxSheetRows {
		return r.refuse(fmt.Sprintf("more than %d rows", maxSheetRows))
	}
	for i := range r.row.repeat {
		number := first + i
		if i > 0 { // The first repetition counted its cells when they were read.
			if r.bytes += r.row.size; r.bytes > r.limit {
				return ErrContentTooLarge
			}
		}
		r.sheet.rows = append(r.sheet.rows, sheetRow{number: number, cells: slices.Clone(r.row.cells)})
		for _, area := range r.row.areas {
			area.firstRow += number
			area.lastRow = min(area.lastRow+number, maxSheetRows)
			r.sheet.merged = append(r.sheet.merged, area)
		}
		if r.row.hides {
			r.book.hidden.Rows++
		}
	}
	return nil
}

// refuse says what is wrong with a sheet. It names positions and repeats no content.
func (r *odsReader) refuse(reason string) error {
	return &TableError{fmt.Sprintf("sheet %d has %s", r.tab, reason)}
}
