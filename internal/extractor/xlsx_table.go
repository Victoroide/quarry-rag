package extractor

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

const (
	// maxHeaderRows bounds the rows that merged cells join to the names of the columns.
	maxHeaderRows = 6
	// maxTitleRows is how many lines can stand between an empty row and the names of the
	// next table on a sheet.
	maxTitleRows = 5

	nameLevel = " / " // Between the names of a column in two rows.
	titleCell = " | " // Between the cells of a line above a table.
)

// tables returns the tables of all sheets, at most so many. A sheet without any value has none.
func (b *workbook) tables(limit, most int) ([]domain.SheetTable, error) {
	taken := make(map[string]bool, len(b.sheets))
	for _, s := range b.sheets {
		taken[s.name] = true
	}
	var tables []domain.SheetTable
	size, named := 0, 0
	for _, s := range b.sheets {
		if err := s.spreadMerged(&size, limit); err != nil {
			return nil, err
		}
		number := 1 // Of the last table with a name of its own.
		before, parts := len(tables), s.split()
		var titles []string // Lines such as "As of | 2024" alone, which belong to the next table.
		for i, rows := range parts {
			name := s.name
			for len(tables) > before && taken[name] {
				number++
				name = fmt.Sprintf("%s (%d)", s.name, number)
			}
			taken[name] = true
			if size += len(name); size > limit {
				return nil, ErrContentTooLarge
			}
			table, err := newSheetTable(name, rows, &size, limit)
			if err != nil {
				return nil, err
			}
			table.Titles = append(titles, table.Titles...)
			if titles = nil; len(table.Rows) == 0 && i+1 < len(parts) {
				titles = table.Titles
				continue
			}
			if len(table.Rows) > 0 {
				if named, err = addNamedSize(named, table.Rows); err != nil {
					return nil, err
				}
			}
			if len(tables) == most {
				return nil, &TableError{fmt.Sprintf("the workbook has more than %d tables; divide it", most)}
			}
			tables = append(tables, table)
		}
	}
	return tables, nil
}

// spreadMerged gives every row of a merged area the value of the area, in its first column.
// Values that the area covers are left out, because no program shows them.
func (s *sheet) spreadMerged(size *int, limit int) error {
	areas := slices.Clone(s.merged)
	slices.SortStableFunc(areas, func(a, b cellRange) int { return cmp.Compare(a.firstRow, b.firstRow) })
	var open []sheetCell // Those of the areas that reach the row, by their column.
	for i := range s.rows {
		row := &s.rows[i]
		open = slices.DeleteFunc(open, func(c sheetCell) bool { return c.lastRow < row.number })
		for len(areas) > 0 && areas[0].firstRow <= row.number {
			if at, ok := row.find(areas[0].firstColumn); ok && areas[0].firstRow == row.number {
				cell := row.cells[at]
				cell.lastRow, cell.lastColumn = areas[0].lastRow, areas[0].lastColumn
				open = append(open, cell)
			}
			areas = areas[1:]
		}
		if len(open) == 0 {
			continue
		}
		slices.SortStableFunc(open, func(a, b sheetCell) int { return cmp.Compare(a.column, b.column) })
		cells := make([]sheetCell, 0, len(row.cells)+len(open))
		at := 0
		for _, area := range open {
			for ; at < len(row.cells) && row.cells[at].column < area.column; at++ {
				cells = append(cells, row.cells[at])
			}
			if len(cells) > 0 && max(cells[len(cells)-1].column, cells[len(cells)-1].lastColumn) >= area.column {
				*size++
				continue // Another area is already there.
			}
			cells = append(cells, area)
			if *size += len(area.text); *size > limit { // The marks between the cells count with the table.
				return ErrContentTooLarge
			}
			for at < len(row.cells) && row.cells[at].column <= area.lastColumn {
				at++
			}
		}
		row.cells = append(cells, row.cells[at:]...)
	}
	return nil
}

func (r *sheetRow) find(column int) (int, bool) {
	return slices.BinarySearchFunc(r.cells, column, func(c sheetCell, column int) int { return cmp.Compare(c.column, column) })
}

func (r *sheetRow) hasNumber() bool {
	return slices.ContainsFunc(r.cells, func(c sheetCell) bool { return c.number })
}

// isGroup reports whether a row above names can group them. A line such as "As of | 2024"
// has one number, a row of years has more.
func (r *sheetRow) isGroup() bool {
	numbers := 0
	for _, cell := range r.cells {
		if cell.number {
			numbers++
		}
	}
	return len(r.cells) >= 2 && numbers != 1
}

// groupsColumns reports whether a merged cell of the row reaches over several columns.
func (r *sheetRow) groupsColumns() bool {
	return slices.ContainsFunc(r.cells, func(c sheetCell) bool { return c.lastColumn > c.column })
}

func isData(r sheetRow) bool { return len(r.cells) >= 2 && r.hasNumber() }

// isYears reports whether the numbers of a row are years, as names of columns can be.
func (r *sheetRow) isYears() bool {
	years, numbers := r.countYears()
	return years >= 2 && years == numbers
}

func (r *sheetRow) countYears() (years, numbers int) {
	for _, cell := range r.cells {
		if !cell.number {
			continue
		}
		numbers++
		if year, err := strconv.Atoi(cell.text); err == nil && year >= 1900 && year <= 2100 {
			years++
		}
	}
	return years, numbers
}

// split divides a sheet into its tables. A table ends at an empty row if names of columns
// follow: after at most a few lines a row of two or more texts or years, and below it one with
// a number.
func (s *sheet) split() [][]sheetRow {
	var parts [][]sheetRow
	start := 0
	for i := 1; i < len(s.rows); i++ {
		if s.rows[i].number > s.rows[i-1].number+1 && startsTable(s.rows[i:]) && slices.ContainsFunc(s.rows[start:i], isData) {
			parts = append(parts, s.rows[start:i])
			start = i
		}
	}
	if start < len(s.rows) {
		parts = append(parts, s.rows[start:])
	}
	return parts
}

func startsTable(rows []sheetRow) bool {
	for i := 0; i+1 < len(rows) && i <= maxTitleRows; i++ {
		if len(rows[i].cells) < 2 {
			continue
		}
		last := i
		for rows[i].groupsColumns() && last-i+2 < maxHeaderRows && last+2 < len(rows) && !rows[last+1].hasNumber() && rows[last+1].number == rows[last].number+1 {
			last++ // Names below merged ones.
		}
		names, data := rows[last], rows[last+1]
		if rows[i].isYears() { // An empty row can follow them.
			return isData(data) && !data.isYears()
		}
		return !rows[i].hasNumber() && isData(data) && data.number == names.number+1 && names.namesNumber(data)
	}
	return false
}

// namesNumber reports whether a number of the row below stands under a cell. If none does, the
// row is one of a table and misses its number.
func (r *sheetRow) namesNumber(below sheetRow) bool {
	return slices.ContainsFunc(below.cells, func(c sheetCell) bool { return c.number && r.covers(c.column) })
}

// covers reports whether a cell of the row, or its merged area, stands in the column.
func (r *sheetRow) covers(column int) bool {
	at, found := r.find(column)
	return found || at > 0 && column <= r.cells[at-1].lastColumn
}

// newSheetTable finds the names of the columns, and writes the rows below them with a cell for
// each column. The lines above the names are the titles.
func newSheetTable(name string, rows []sheetRow, size *int, limit int) (domain.SheetTable, error) {
	table := domain.SheetTable{Name: name}
	columns := usedColumns(rows)
	first, last := header(rows, len(columns))
	if last+1 >= len(rows) { // Nothing stands below the names, so they are lines too.
		first = len(rows)
	}
	for _, row := range rows[:first] {
		texts := make([]string, len(row.cells))
		for i, cell := range row.cells {
			texts[i] = strings.TrimSpace(cell.text)
		}
		table.Titles = append(table.Titles, strings.Join(texts, titleCell))
	}
	if first == len(rows) {
		return table, nil
	}
	*size += (len(rows) - last) * len(columns)
	if *size > limit {
		return table, ErrContentTooLarge
	}
	names := make([]string, len(columns))
	starts := make([]bool, len(columns)) // The columns where a name of a row above starts.
	for _, row := range rows[first : last+1] {
		for i, part := range row.names(columns, starts, row.number == rows[last].number) {
			part = strings.TrimSpace(part)
			if part == "" || names[i] == part || strings.HasSuffix(names[i], nameLevel+part) {
				continue
			}
			if names[i] != "" {
				part = nameLevel + part
			}
			if *size += len(part); *size > limit { // A merged name counts for each of its columns.
				return table, ErrContentTooLarge
			}
			names[i] += part
		}
	}
	table.Rows = append(table.Rows, columnNames(names))
	for _, row := range rows[last+1:] {
		cells := make([]string, len(columns))
		at := 0
		for _, cell := range row.cells {
			for columns[at] != cell.column {
				at++
			}
			cells[at] = cell.text
		}
		table.Rows = append(table.Rows, cells)
	}
	return table, nil
}

func usedColumns(rows []sheetRow) []int {
	used := make(map[int]bool)
	for _, row := range rows {
		for _, cell := range row.cells {
			used[cell.column] = true
		}
	}
	columns := make([]int, 0, len(used))
	for column := range used {
		columns = append(columns, column)
	}
	slices.Sort(columns)
	return columns
}

// header returns the first and the last row with names of columns: the first row that fills
// at least half of the columns with two or more cells, the rows that its merged cells reach,
// and the rows of two or more cells directly above it, which group the names.
func header(rows []sheetRow, columns int) (first, last int) {
	if columns == 1 {
		return 0, 0
	}
	first = -1
	for i := range rows {
		if len(rows[i].cells) >= 2 && 2*rows[i].filled() >= columns && !isTitle(rows[i:], columns) {
			first = i
			break
		}
	}
	if first < 0 {
		first = slices.IndexFunc(rows, func(row sheetRow) bool { return len(row.cells) >= 2 })
	}
	if first < 0 {
		return len(rows), len(rows)
	}
	last = first
	for i := first; i <= last; i++ {
		for _, cell := range rows[i].cells {
			end := last
			for end+1 < len(rows) && end-first < maxHeaderRows && rows[end+1].number <= cell.lastRow {
				end++
			}
			if end-first < maxHeaderRows { // A longer area is one of the rows.
				last = end
			}
		}
	}
	last = belowGroups(rows, first, last)
	for first > 0 && last-first+1 < maxHeaderRows && rows[first-1].number == rows[first].number-1 && rows[first-1].isGroup() {
		first--
	}
	return first, last
}

// isTitle tells a line such as "As of | 2024" from names that leave out a column: it has a
// number and texts follow, or an empty row follows. An empty row, or a line such as "in EUR" below
// years, can also stand between names and their values. Then the next row of two or more cells has
// a number, and it starts further left than the names, or these are more than two cells.
func isTitle(rows []sheetRow, columns int) bool {
	if len(rows) == 1 || rows[0].filled() >= columns {
		return false
	}
	if rows[1].number == rows[0].number+1 && (!rows[0].hasNumber() || len(rows[1].cells) >= 2) {
		return rows[0].hasNumber() && !rows[1].hasNumber()
	}
	next := 1 + slices.IndexFunc(rows[1:], func(r sheetRow) bool { return len(r.cells) >= 2 })
	return next == 0 || !rows[next].hasNumber() || len(rows[0].cells) == 2 && rows[0].cells[0].column <= rows[next].cells[0].column
}

// belowGroups returns the last row of names. Merged names only group columns, so the rows
// of texts below them, down to the first row with a number, are names too, and so is a row of
// years. Without merged cells that is the next row, if it starts below a later name and at
// least half of its cells stand below no name: groups have one name for two or more columns.
func belowGroups(rows []sheetRow, first, last int) int {
	names := rows[last]
	if !names.groupsColumns() {
		if last+1 == len(rows) || last-first+1 == maxHeaderRows {
			return last
		}
		next := rows[last+1]
		if next.number != names.number+1 || next.hasNumber() || len(next.cells) < 2 || next.cells[0].column <= names.cells[0].column {
			return last
		}
		unnamed := 0
		for _, cell := range next.cells {
			if _, named := names.find(cell.column); !named {
				unnamed++
			}
		}
		if 2*unnamed >= len(next.cells) {
			return last + 1
		}
		return last
	}
	for end := last; end+1 < len(rows) && end-first < maxHeaderRows; end++ {
		switch next := rows[end+1]; {
		case next.number == rows[end].number+1 && areYearsOf(rows[first:end+1], rows[end+1:]):
			return end + 1
		case next.hasNumber() || end > last && len(next.cells) < 2:
			return end
		case next.number != rows[end].number+1:
			return last
		}
	}
	return last
}

// areYearsOf reports whether the first of the rows below merged names holds years that belong to
// the names. Its other cells stand below no name, as they do not in "Ada | 1990 | 1995", and the
// next row with two or more cells has values: less than half of its numbers are years.
func areYearsOf(names, below []sheetRow) bool {
	if !below[0].isYears() {
		return false
	}
	for _, cell := range below[0].cells {
		if cell.number != slices.ContainsFunc(names, func(r sheetRow) bool { return r.covers(cell.column) }) {
			return false
		}
	}
	next := slices.IndexFunc(below[1:], func(r sheetRow) bool { return len(r.cells) >= 2 })
	if next < 0 {
		return false
	}
	years, numbers := below[1+next].countYears()
	return 2*years < numbers
}

// filled counts the columns of a row that have a value or stand in a merged area with one.
func (r *sheetRow) filled() int {
	n := 0
	for _, cell := range r.cells {
		n += max(cell.lastColumn-cell.column, 0) + 1
	}
	return n
}

// names returns the name that a row of names has for each column. In a row above the last
// one a name also holds for the columns to its right, up to the end of its merged area, to
// the next name, or to the start of a name in a row above, which starts keeps.
func (r *sheetRow) names(columns []int, starts []bool, last bool) []string {
	names := make([]string, len(columns))
	at, open := -1, false
	for i, column := range columns {
		if at+1 < len(r.cells) && r.cells[at+1].column == column {
			at++
			open, starts[i] = true, true
		} else if starts[i] {
			open = false
		}
		if at < 0 {
			continue
		}
		if cell := r.cells[at]; column <= max(cell.column, cell.lastColumn) || cell.lastColumn == 0 && !last && open {
			names[i] = cell.text
		}
	}
	return names
}
