package domain

import (
	"encoding/csv"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TableSeparatorLine starts a first line that names the separator of a table, as spreadsheet
// programs write and read it.
const TableSeparatorLine = "sep="

// TableRows tells which rows of a table a chunk holds, counted from 1 without the names of the
// columns. A row that is divided between chunks counts in each of them, and a row without any
// text belongs to the chunk before it.
type TableRows struct {
	First int `json:"first"`
	Last  int `json:"last"`
	Total int `json:"total"`
}

// FormatTable writes the rows of a table as its stored text: a tab between two cells, a
// line feed between two rows, and quotes around a cell only where ParseTable needs them.
// The first row holds the names of the columns. A cell must not contain a carriage return.
func FormatTable(rows [][]string) string {
	var b strings.Builder
	for i, row := range rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		for j, cell := range row {
			if j > 0 {
				b.WriteByte('\t')
			}
			if len(row) == 1 && cell == "" || needsQuotes(cell) {
				b.WriteByte('"')
				b.WriteString(strings.ReplaceAll(cell, `"`, `""`))
				b.WriteByte('"')
				continue
			}
			b.WriteString(cell)
		}
	}
	return b.String()
}

// needsQuotes also holds for white space at an edge, which would get lost at the end of a text.
func needsQuotes(cell string) bool {
	first, _ := utf8.DecodeRuneInString(cell)
	last, _ := utf8.DecodeLastRuneInString(cell)
	return strings.ContainsAny(cell, "\t\n\"") || unicode.IsSpace(first) || unicode.IsSpace(last)
}

// TableFile returns the stored text of a table as a file. Its first line names the separator,
// so the file is read as the same table whatever its cells contain.
func TableFile(text string) []byte { return []byte(TableSeparatorLine + "\t\n" + text) }

// ParseTable reads the text that FormatTable wrote.
func ParseTable(text string) ([][]string, error) {
	r := csv.NewReader(strings.NewReader(text))
	r.Comma = '\t'
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("domain: read stored table: %w", err)
	}
	return rows, nil
}

// SheetMark starts the first cell of the line in front of each table of a stored workbook.
// XML has no such character, so a reader of workbooks can keep it out of all other cells.
const SheetMark = "\f"

// SheetTable is one table of a workbook.
type SheetTable struct {
	Name   string     // Of its sheet, with a number if the sheet has more tables.
	Titles []string   // The lines above the table.
	Rows   [][]string // The names of the columns and the rows, or nothing for a sheet with lines alone.
}

// FormatSheets writes the tables of a workbook as its stored text: for each table a line with
// the mark, the name and the titles, and below it the table in the form of FormatTable.
func FormatSheets(tables []SheetTable) string {
	var records [][]string
	for _, table := range tables {
		records = append(records, append([]string{SheetMark + table.Name}, table.Titles...))
		records = append(records, table.Rows...)
	}
	return FormatTable(records)
}

// ParseSheets reads the text that FormatSheets wrote.
func ParseSheets(text string) ([]SheetTable, error) {
	records, err := ParseTable(text)
	if err != nil {
		return nil, err
	}
	var tables []SheetTable
	for _, record := range records {
		if name, ok := strings.CutPrefix(record[0], SheetMark); ok {
			tables = append(tables, SheetTable{Name: name, Titles: record[1:]})
			continue
		}
		if len(tables) == 0 {
			return nil, errors.New("domain: stored workbook does not start with a sheet")
		}
		table := &tables[len(tables)-1]
		table.Rows = append(table.Rows, record)
	}
	return tables, nil
}

// HiddenParts counts what a spreadsheet program does not show of a workbook at first. Hidden
// sheets are left out. Hidden rows and columns are read, because a filter hides rows that
// still count.
type HiddenParts struct {
	Sheets  int `json:"sheets"`
	Rows    int `json:"rows"`    // Of the visible sheets, those with a value.
	Columns int `json:"columns"` // Of the visible sheets, those with a value.
}
