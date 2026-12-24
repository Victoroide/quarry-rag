package domain

import (
	"encoding/csv"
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
