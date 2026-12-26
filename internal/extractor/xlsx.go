package extractor

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

const (
	// maxSheetRows and maxSheetColumns are those of the format.
	maxSheetRows    = 1 << 20
	maxSheetColumns = 1 << 14
	// maxWorkbookSheets bounds the parts that one workbook opens.
	maxWorkbookSheets = 1000
	// maxWorkbookTables bounds the tables of all sheets. Each of them becomes at least one chunk.
	maxWorkbookTables = 5000
	// maxSheetNameBytes leaves room above the 31 characters that Excel allows.
	maxSheetNameBytes = 255
)

// workbook holds the cells of the visible sheets of a file.
type workbook struct {
	sheets []sheet
	hidden domain.HiddenParts
}

type sheet struct {
	name   string
	rows   []sheetRow // Those with a value, in their order.
	merged []cellRange
}

type sheetRow struct {
	number int // From 1.
	cells  []sheetCell
}

type sheetCell struct {
	column int // From 1.
	text   string
	number bool // Also a date, a time, a duration, or what stands in the place of a number.
	// lastRow and lastColumn end the merged area of the cell, or are 0.
	lastRow, lastColumn int
}

type cellRange struct{ firstRow, firstColumn, lastRow, lastColumn int }

type xlsxExtractor struct{}

func (e *xlsxExtractor) Type() FileType { return FileTypeXLSX }

// Extract returns the tables of all visible sheets as the text of domain.FormatSheets.
func (e *xlsxExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	text, _, err := ExtractWorkbook(ctx, r)
	return text, err
}

// ExtractWorkbook is Extract with the count of what the workbook hides.
func ExtractWorkbook(ctx context.Context, r io.Reader) (string, domain.HiddenParts, error) {
	data, err := readSource(ctx, r)
	if err != nil {
		return "", domain.HiddenParts{}, fmt.Errorf("extractor: xlsx: read: %w", err)
	}
	text, book, err := workbookText(ctx, data, domain.MaxContentBytes)
	if err != nil {
		return "", domain.HiddenParts{}, fmt.Errorf("extractor: xlsx: %w", err)
	}
	return text, book.hidden, nil
}

func workbookText(ctx context.Context, data []byte, limit int) (string, *workbook, error) {
	book, err := readWorkbook(ctx, data, limit)
	if err != nil {
		return "", nil, err
	}
	text, err := book.text(limit)
	if err != nil {
		return "", nil, err
	}
	return text, book, nil
}

// text returns the tables of the visible sheets in their stored form.
func (b *workbook) text(limit int) (string, error) {
	tables, err := b.tables(limit, maxWorkbookTables)
	if err != nil {
		return "", err
	}
	if len(tables) == 0 {
		return "", ErrNoText
	}
	text := domain.FormatSheets(tables)
	if len(text) > limit {
		return "", ErrContentTooLarge
	}
	return text, nil
}

type workbookReader struct {
	pkg     *docxPackage
	limit   int // The most bytes of the text of all cells.
	bytes   int
	strings []string       // As cells show them.
	formats []numberFormat // By the style of a cell.
	from1904,
	stale, // The results of formulas wait for a program that calculates them.
	stringsRead bool
	book workbook
}

// sheetEntry is a sheet in the list of a workbook.
type sheetEntry struct {
	name, id string
	hidden   bool
}

// readWorkbook reads the stored values of a workbook. Formulas are not calculated: a cell
// has the result that the program stored with it.
func readWorkbook(ctx context.Context, data []byte, limit int) (*workbook, error) {
	zr, err := openDOCXPackage(data)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	r := workbookReader{pkg: newDOCXPackage(zr), limit: limit}
	r.pkg.work = docxDetectionWork(ctx)
	if err := r.read(ctx); err != nil {
		return nil, err
	}
	return &r.book, nil
}

func (r *workbookReader) read(ctx context.Context) error {
	main, err := r.pkg.relatedMainPart(ctx)
	if err != nil {
		return err
	}
	rels, err := r.pkg.relationships(ctx, docxRelationshipsName(main))
	if err != nil {
		return err
	}
	entries, err := r.entries(ctx, main)
	if err != nil {
		return err
	}
	if err := r.styles(ctx, main, rels); err != nil {
		return err
	}
	read, named := make(map[string]bool, len(entries)), make(map[string]bool, len(entries))
	tab := 0 // The position among the sheets that a program shows.
	for _, entry := range entries {
		if !entry.hidden {
			tab++
		}
		if links := rels.byID[entry.id]; len(links) > 0 && (links[0].kind == "chartsheet" || links[0].kind == "dialogsheet") {
			continue // It has no cells.
		}
		if entry.hidden {
			r.book.hidden.Sheets++
			continue
		}
		if named[entry.name] {
			return &TableError{fmt.Sprintf("sheet %d has the name of another sheet; rename it", tab)}
		}
		named[entry.name] = true
		name, err := rels.explicit(main, "worksheet", entry.id)
		if err != nil {
			return err
		}
		if read[name] {
			return &TableError{fmt.Sprintf("sheet %d has the cells of another sheet", tab)}
		}
		read[name] = true
		if err := r.sharedStrings(ctx, main, rels); err != nil {
			return err
		}
		if err := r.sheet(ctx, name, entry.name, tab); err != nil {
			return err
		}
	}
	return nil
}

// entries returns the list of sheets in the order of their tabs.
func (r *workbookReader) entries(ctx context.Context, main string) ([]sheetEntry, error) {
	var entries []sheetEntry
	err := r.readPart(ctx, main, theWorkbook, "workbook", func(token xml.Token, depth int) error {
		element, ok := token.(xml.StartElement)
		if !ok || !isSpreadsheetNamespace(element.Name.Space) {
			return nil
		}
		switch {
		case depth == 2 && element.Name.Local == "workbookPr":
			r.from1904 = xmlTrue(sheetAttr(element, "date1904"))
		case depth == 2 && element.Name.Local == "calcPr":
			r.stale = xmlTrue(sheetAttr(element, "fullCalcOnLoad"))
		case depth == 3 && element.Name.Local == "sheet":
			name, err := checkedSheetName(len(entries), sheetAttr(element, "name"))
			if err != nil {
				return err
			}
			state := sheetAttr(element, "state")
			entries = append(entries, sheetEntry{
				name:   name,
				id:     docxAttr(element, "id", isDOCXOfficeNamespace),
				hidden: state == "hidden" || state == "veryHidden",
			})
		}
		return nil
	})
	return entries, err
}

// styles reads the number format of each cell style.
func (r *workbookReader) styles(ctx context.Context, main string, rels docxRelationships) error {
	name, err := rels.implicit(main, "styles")
	if err != nil || name == "" {
		return err
	}
	custom := make(map[string]numberFormat)
	parent := ""
	return r.readPart(ctx, name, theWorkbook, "styleSheet", func(token xml.Token, depth int) error {
		element, ok := token.(xml.StartElement)
		if !ok || !isSpreadsheetNamespace(element.Name.Space) {
			return nil
		}
		switch {
		case depth == 2:
			parent = element.Name.Local
		case depth == 3 && parent == "numFmts" && element.Name.Local == "numFmt":
			custom[sheetAttr(element, "numFmtId")] = parseNumberFormat(sheetAttr(element, "formatCode"))
		case depth == 3 && parent == "cellXfs" && element.Name.Local == "xf":
			id := sheetAttr(element, "numFmtId")
			format, ok := custom[id]
			if !ok {
				format = parseNumberFormat(builtinNumberFormats[id])
			}
			r.formats = append(r.formats, format)
		}
		return nil
	})
}

// sharedStrings reads the list of texts that cells name by their position.
func (r *workbookReader) sharedStrings(ctx context.Context, main string, rels docxRelationships) error {
	if r.stringsRead {
		return nil
	}
	r.stringsRead = true
	name, err := rels.implicit(main, "sharedStrings")
	if err != nil || name == "" {
		return err
	}
	var item richText
	return r.readPart(ctx, name, theWorkbook, "sst", func(token xml.Token, depth int) error {
		if element, ok := token.(xml.StartElement); ok && depth == 2 {
			item = richText{depth: depth, skip: element.Name.Local != "si"}
			return nil
		}
		item.visit(token, depth)
		if _, ok := token.(xml.EndElement); ok && depth == 2 && !item.skip {
			text := cellText(item.String())
			if strings.TrimSpace(text) == "" {
				text = ""
			}
			r.strings = append(r.strings, text)
		}
		return nil
	})
}

func (r *workbookReader) sheet(ctx context.Context, part, name string, position int) error {
	visitor := sheetVisitor{reader: r, position: position, sheet: sheet{name: name}}
	if err := r.readPart(ctx, part, fmt.Sprintf("sheet %d", position), "worksheet", visitor.visit); err != nil {
		return err
	}
	r.book.add(visitor.sheet, visitor.hidden)
	return nil
}

// add keeps a sheet, and counts its columns with a value that are hidden.
func (b *workbook) add(s sheet, hidden []bool) {
	b.sheets = append(b.sheets, s)
	for _, column := range usedColumns(s.rows) {
		if column < len(hidden) && hidden[column] {
			b.hidden.Columns++
		}
	}
}

// checkedSheetName returns the name of the sheet that follows count others, or says why the
// workbook cannot have it.
func checkedSheetName(count int, name string) (string, error) {
	if count == maxWorkbookSheets {
		return "", &TableError{fmt.Sprintf("the workbook has more than %d sheets; divide it", maxWorkbookSheets)}
	}
	if name = strings.Map(noControl, name); len(name) > maxSheetNameBytes {
		return "", &TableError{fmt.Sprintf("the name of sheet %d is longer than %d bytes", count+1, maxSheetNameBytes)}
	}
	return name, nil
}

// theWorkbook names in a refusal what is no sheet.
const theWorkbook = "the workbook"

// readPart reads one part of the file. A part that is too large is refused under the name that
// a person knows, because many values or formats of empty cells are no damage.
func (r *workbookReader) readPart(ctx context.Context, name, known, root string, visit func(xml.Token, int) error) error {
	part, err := r.pkg.part(name)
	if part == nil {
		return cmp.Or(err, fmt.Errorf("missing part %q", name))
	}
	if part.UncompressedSize64 > min(maxDocumentXMLBytes, maxDOCXXMLWorkBytes-r.pkg.work) {
		return &TableError{fmt.Sprintf("%s is too large: unpacked, a sheet or the list of texts can have %d MiB and the workbook %d MiB; divide it, or clear the formats of empty cells",
			known, maxDocumentXMLBytes>>20, maxDOCXXMLWorkBytes>>20)}
	}
	markup := docxMarkup{visit: visit, understands: understandsXLSXMarkup}
	return readDOCXPart(part, &r.pkg.work, maxDocumentXMLBytes, func(in io.Reader) error {
		return readDOCXXML(ctx, in, root, isSpreadsheetNamespace, markup.token)
	})
}

func isSpreadsheetNamespace(namespace string) bool {
	return namespace == wordprocessingml.Spreadsheet || namespace == wordprocessingml.StrictSpreadsheet
}

func understandsXLSXMarkup(namespace string) bool {
	return isSpreadsheetNamespace(namespace) || isDrawingNamespace(namespace) || isDOCXOfficeNamespace(namespace)
}

func sheetAttr(element xml.StartElement, local string) string {
	return docxAttr(element, local, func(namespace string) bool { return namespace == "" })
}

// noControl replaces the characters that would divide the line of a sheet.
func noControl(r rune) rune {
	if unicode.IsControl(r) {
		return ' '
	}
	return r
}

func xmlTrue(value string) bool { return value == "1" || value == "true" }

// isHidden reports whether a row or a column is marked as hidden, or has a height or width of 0.
func isHidden(element xml.StartElement, sizeAttr string) bool {
	size, err := strconv.ParseFloat(sheetAttr(element, sizeAttr), 64)
	return xmlTrue(sheetAttr(element, "hidden")) || err == nil && size == 0
}

// richText joins the runs of a text and leaves out its phonetic reading.
type richText struct {
	strings.Builder
	depth int // Of the element that holds the text.
	skip  bool
	inRun bool // Inside an element t that belongs to the text.
	aside int  // The depth of a phonetic reading, or 0.
}

func (t *richText) visit(token xml.Token, depth int) {
	switch element := token.(type) {
	case xml.StartElement:
		if element.Name.Local == "rPh" && t.aside == 0 {
			t.aside = depth
		}
		t.inRun = element.Name.Local == "t" && t.aside == 0
	case xml.EndElement:
		t.inRun = false
		if depth == t.aside {
			t.aside = 0
		}
	case xml.CharData:
		if t.inRun && !t.skip {
			_, _ = t.Write(element)
		}
	}
}

// sheetVisitor collects the cells of one sheet.
type sheetVisitor struct {
	reader   *workbookReader
	position int // Among the visible sheets, from 1.
	sheet    sheet
	section  string // The child of the root that is open.
	hidden   []bool // The columns up to the last one with a setting, by their number.
	row      sheetRow
	rowHides bool
	column   int
	kind     string // The type of the open cell.
	style    int
	value    strings.Builder
	inValue  bool
	formula  bool
	hasValue bool
	inline   richText
}

func (v *sheetVisitor) visit(token xml.Token, depth int) error {
	switch element := token.(type) {
	case xml.StartElement:
		if !isSpreadsheetNamespace(element.Name.Space) {
			return nil
		}
		return v.start(element, depth)
	case xml.EndElement:
		if v.section == "sheetData" && isSpreadsheetNamespace(element.Name.Space) {
			return v.end(element, depth)
		}
	case xml.CharData:
		if v.inValue {
			v.value.Write(element)
		} else if depth > 4 && v.kind == "inlineStr" {
			v.inline.visit(token, depth)
		}
	}
	return nil
}

func (v *sheetVisitor) start(element xml.StartElement, depth int) error {
	name := element.Name.Local
	if depth == 2 {
		v.section = name
		return nil
	}
	switch {
	case v.section == "mergeCells" && depth == 3 && name == "mergeCell":
		area, ok := parseRange(sheetAttr(element, "ref"))
		if !ok {
			return v.refuse("a merged area without a valid address")
		}
		if area.firstRow != area.lastRow || area.firstColumn != area.lastColumn {
			v.sheet.merged = append(v.sheet.merged, area)
		}
	case v.section == "cols" && depth == 3 && name == "col":
		v.addColumns(element)
	case v.section != "sheetData":
	case depth == 3 && name == "row":
		number := v.row.number + 1
		if r := sheetAttr(element, "r"); r != "" {
			var err error
			if number, err = strconv.Atoi(r); err != nil || number <= v.row.number {
				return v.refuse("rows that are not in their order")
			}
		}
		if number > maxSheetRows {
			return v.refuse(fmt.Sprintf("more than %d rows", maxSheetRows))
		}
		v.row, v.column, v.rowHides = sheetRow{number: number}, 0, isHidden(element, "ht")
	case depth == 4 && name == "c":
		return v.openCell(element)
	case depth == 5 && (name == "v" || name == "is"):
		if v.hasValue {
			return v.refuse("a cell with two values")
		}
		if (name == "is") != (v.kind == "inlineStr") {
			return v.refuse("a value that does not fit the type of its cell")
		}
		v.inValue, v.hasValue = name == "v", true
	case depth == 5 && name == "f":
		v.formula = true
	case depth >= 5 && v.kind == "inlineStr":
		v.inline.visit(element, depth)
	}
	return nil
}

// addColumns notes whether the next columns are hidden. Their settings stand in order, and
// a column keeps its first one.
func (v *sheetVisitor) addColumns(element xml.StartElement) {
	first, err := strconv.Atoi(sheetAttr(element, "min"))
	last, errLast := strconv.Atoi(sheetAttr(element, "max"))
	if err != nil || errLast != nil || first < 1 {
		return
	}
	hides := isHidden(element, "width")
	for column := len(v.hidden); column <= min(last, maxSheetColumns); column++ {
		v.hidden = append(v.hidden, hides && column >= first)
	}
}

func (v *sheetVisitor) openCell(element xml.StartElement) error {
	column := v.column + 1
	if ref := sheetAttr(element, "r"); ref != "" {
		row, named, ok := parseCell(ref)
		if !ok {
			return v.refuse("a cell without a valid address")
		}
		if row != v.row.number || named <= v.column {
			return v.refuse("cells that are not in their order")
		}
		column = named
	}
	if column > maxSheetColumns {
		return v.refuse(fmt.Sprintf("more than %d columns", maxSheetColumns))
	}
	v.style = 0
	if s := sheetAttr(element, "s"); s != "" {
		var err error
		if v.style, err = strconv.Atoi(s); err != nil || v.style < 0 || v.style >= max(len(v.reader.formats), 1) {
			return v.refuse("a cell with a style that does not exist")
		}
	}
	v.column, v.kind, v.formula, v.hasValue, v.inline = column, sheetAttr(element, "t"), false, false, richText{}
	v.value.Reset()
	return nil
}

func (v *sheetVisitor) end(element xml.EndElement, depth int) error {
	switch {
	case depth == 3 && element.Name.Local == "row":
		if len(v.row.cells) > 0 {
			v.sheet.rows = append(v.sheet.rows, v.row)
			if v.rowHides {
				v.reader.book.hidden.Rows++
			}
			v.row.cells = nil
		}
	case depth == 4 && element.Name.Local == "c":
		return v.closeCell()
	case depth == 5 && element.Name.Local == "v":
		v.inValue = false
	case depth >= 5 && v.kind == "inlineStr":
		v.inline.visit(element, depth)
	}
	return nil
}

func (v *sheetVisitor) closeCell() error {
	// Some programs write an empty element for a result that they do not have. Only a text can be empty.
	if v.formula && (v.reader.stale || !v.hasValue || v.kind != "str" && strings.TrimSpace(v.value.String()) == "") {
		return v.refuse("a formula without its result; open the workbook in a spreadsheet program and save it again")
	}
	text, err := v.text()
	if err != nil || strings.TrimSpace(text) == "" {
		return err
	}
	if v.reader.bytes += len(text) + 1; v.reader.bytes > v.reader.limit {
		return ErrContentTooLarge
	}
	v.row.cells = append(v.row.cells, sheetCell{column: v.column, text: text, number: v.isNumber(text)})
	return nil
}

// isNumber also holds for what stands in the place of a number: an error, true or false, or a
// mark such as a dash.
func (v *sheetVisitor) isNumber(text string) bool {
	return v.kind == "" || v.kind == "n" || v.kind == "d" || v.kind == "e" || v.kind == "b" || strings.Trim(text, "-–—.… ") == ""
}

// text returns the text of the cell that ends, as a reader of the sheet understands it.
func (v *sheetVisitor) text() (string, error) {
	value := v.value.String()
	switch v.kind {
	case "s":
		if value = strings.TrimSpace(value); value == "" {
			return "", nil
		}
		at, err := strconv.Atoi(value)
		if err != nil || at < 0 || at >= len(v.reader.strings) {
			return "", v.refuse("a cell with a text that is not in the list of texts")
		}
		return v.reader.strings[at], nil
	case "inlineStr":
		return cellText(v.inline.String()), nil
	case "str":
		return cellText(value), nil
	case "e":
		return cellText(strings.TrimSpace(value)), nil
	case "b":
		switch strings.TrimSpace(value) {
		case "":
			return "", nil
		case "0", "false":
			return "FALSE", nil
		case "1", "true":
			return "TRUE", nil
		}
		return "", v.refuse("a cell that is neither true nor false")
	case "d":
		return cellText(isoDate(strings.TrimSpace(value))), nil
	case "", "n":
		if value = strings.TrimSpace(value); value == "" {
			return "", nil
		}
		number, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
			return "", v.refuse("a number that cannot be read")
		}
		var format numberFormat
		if v.style < len(v.reader.formats) {
			format = v.reader.formats[v.style]
		}
		return format.text(number, v.reader.from1904), nil
	}
	return "", v.refuse("a cell of an unknown type")
}

// refuse says what is wrong with a sheet. It names positions and repeats no content.
func (v *sheetVisitor) refuse(reason string) error {
	where := fmt.Sprintf("sheet %d", v.position)
	if v.section == "sheetData" && v.row.number > 0 {
		where += fmt.Sprintf(", near row %d,", v.row.number)
	}
	return &TableError{fmt.Sprintf("%s has %s", where, reason)}
}

// cellText decodes the escapes of the format and gives every line the same end. A character
// that XML does not have becomes a space, so no text holds the mark of a stored sheet.
func cellText(text string) string {
	if strings.Contains(text, "_x") {
		text = decodeCellEscapes(text)
	}
	if strings.Contains(text, "\r") {
		text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	}
	return text
}

// decodeCellEscapes replaces _xHHHH_, which stands for one character.
func decodeCellEscapes(text string) string {
	var b strings.Builder
	for {
		at := strings.Index(text, "_x")
		if at < 0 || len(text) < at+7 {
			b.WriteString(text)
			return b.String()
		}
		code, err := strconv.ParseUint(text[at+2:at+6], 16, 16)
		if err != nil || text[at+6] != '_' || code >= 0xD800 && code < 0xE000 {
			b.WriteString(text[:at+2])
			text = text[at+2:]
			continue
		}
		if code < ' ' && code != '\t' && code != '\n' && code != '\r' || code >= 0xFFFE {
			code = ' '
		}
		b.WriteString(text[:at])
		b.WriteRune(rune(code))
		text = text[at+7:]
	}
}

// parseCell reads an address such as B7.
func parseCell(ref string) (row, column int, ok bool) {
	i := 0
	for ; i < len(ref) && i < 4 && ref[i] >= 'A' && ref[i] <= 'Z'; i++ {
		column = column*26 + int(ref[i]-'A') + 1
	}
	if i == 0 || column > maxSheetColumns || i == len(ref) || ref[i] < '1' || ref[i] > '9' {
		return 0, 0, false
	}
	row, err := strconv.Atoi(ref[i:])
	return row, column, err == nil && row <= maxSheetRows
}

func parseRange(ref string) (cellRange, bool) {
	first, last, pair := strings.Cut(ref, ":")
	if !pair {
		last = first
	}
	var area cellRange
	var ok, okLast bool
	area.firstRow, area.firstColumn, ok = parseCell(first)
	area.lastRow, area.lastColumn, okLast = parseCell(last)
	return area, ok && okLast && area.firstRow <= area.lastRow && area.firstColumn <= area.lastColumn
}
