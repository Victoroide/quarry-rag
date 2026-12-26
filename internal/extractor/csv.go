package extractor

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

const (
	// separatorRecords is how many records have to agree on the separator of a table.
	separatorRecords = 50
	// maxNamedTableBytes limits a table that is written with the name of the column in front
	// of every cell. No cutting repeats the names more often.
	maxNamedTableBytes = 8 * domain.MaxContentBytes
	// tableSourceBytes leaves room for the first line of domain.TableFile.
	tableSourceBytes = domain.MaxContentBytes + len(domain.TableSeparatorLine) + 2
)

// tableSeparators are the separators that a table can have, with their names.
var tableSeparators = []struct {
	comma rune
	name  string
}{{',', "comma"}, {';', "semicolon"}, {'\t', "tab"}, {'|', "vertical bar"}}

const nameSeparator = "a first line such as sep=; names the separator"

// TableError says why a file cannot be read as a table. It names a line of the file and never
// repeats any content.
type TableError struct{ reason string }

func (e *TableError) Error() string { return e.reason }

type tabSeparatedKey struct{}

type csvExtractor struct{}

func (e *csvExtractor) Type() FileType { return FileTypeCSV }

// Extract reads a table and returns the text of domain.FormatTable. The encodings are those
// of plain text. The first record with a cell that is not blank holds the names of the
// columns, and every later record is kept, also one without any text. A table that can be
// read in two ways, or that has a row with more or fewer cells than names, is refused.
func (e *csvExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	enc := textEncodingOf(ctx)
	text, err := textDecoder{limit: tableSourceBytes, spaces: true, legacy: enc.legacy}.read(ctx, r, maxSourceBytes)
	if err != nil {
		return "", enc.explain(err)
	}
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	if at := strings.IndexByte(text, 0); at >= 0 {
		return "", nulInTable(text[:at])
	}
	rows, err := readTable(ctx, text)
	if err != nil {
		return "", err
	}
	text = domain.FormatTable(rows)
	if err := checkTextLimit(len(text)); err != nil {
		return "", err
	}
	return text, nil
}

// nulInTable refuses a table for its first NUL character. before is what stands in front of it.
func nulInTable(before string) error {
	line := 1 + strings.Count(before, "\n") + strings.Count(before, "\r") - strings.Count(before, "\r\n")
	return &TableError{fmt.Sprintf("line %d has a NUL character, so the file is damaged or in another encoding", line)}
}

func readTable(ctx context.Context, text string) ([][]string, error) {
	text, comma, err := namedSeparator(text)
	if err != nil {
		return nil, err
	}
	lines := 0 // The lines in front of the table.
	if comma != 0 {
		lines = 1
	}
	if strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(`,;|"`, r) }) == "" {
		return nil, fmt.Errorf("extractor: table: %w", ErrNoText)
	}
	if comma == 0 {
		tabs, _ := ctx.Value(tabSeparatedKey{}).(bool)
		if comma, err = findSeparator(text, tabs); err != nil {
			return nil, err
		}
	}
	records, err := readRecords(text, comma, -1)
	if err != nil {
		return nil, recordError(err, lines)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	first := slices.IndexFunc(records, hasText)
	if first < 0 || !slices.ContainsFunc(records[first+1:], hasText) {
		return nil, &TableError{"the table has names of columns and no row"}
	}
	width := len(records[first])
	for i, row := range records {
		if i <= first || len(row) == width {
			continue
		}
		if hasText(row) { // Its cells would stand under the names of other columns.
			return nil, &TableError{fmt.Sprintf("the row that starts on line %d has another number of cells (%d) than the names of the columns (%d); put a cell with the separator or a line end in quotes, and leave out titles, notes and other tables", startLine(text, comma, i)+lines, len(row), width)}
		}
		records[i] = row[:min(len(row), width)]
	}
	records = records[first:]
	records[0] = columnNames(records[0])
	if _, err := addNamedSize(0, records); err != nil {
		return nil, err
	}
	return records, nil
}

// startLine returns the line on which the record with this index starts.
func startLine(text string, comma rune, index int) int {
	r := newReader(text, comma)
	r.ReuseRecord = true
	for range index + 1 {
		_, _ = r.Read() // The whole text was read before without an error.
	}
	line, _ := r.FieldPos(0)
	return line
}

// namedSeparator returns the separator that the first line names, and the text after that line.
func namedSeparator(text string) (rest string, comma rune, err error) {
	line, rest, _ := strings.Cut(text, "\n")
	if len(line) < len(domain.TableSeparatorLine) || !strings.EqualFold(line[:len(domain.TableSeparatorLine)], domain.TableSeparatorLine) {
		return text, 0, nil
	}
	named := line[len(domain.TableSeparatorLine):]
	for _, separator := range tableSeparators {
		// A program that takes this line for a row writes it again with a separator for each column.
		if named != "" && strings.Trim(named, string(separator.comma)) == "" {
			return rest, separator.comma, nil
		}
	}
	if utf8.RuneCountInString(named) > 1 {
		return text, 0, nil // A name of a column that starts like this.
	}
	return "", 0, &TableError{"the first line, sep=, has to name a comma, semicolon, tab or vertical bar"}
}

// findSeparator returns the only separator that gives the first records the same number of
// cells, at least two. A text without any separator is a table with one column.
func findSeparator(text string, tabs bool) (rune, error) {
	switch {
	case !strings.ContainsAny(text, ",;\t|"):
		return ',', nil
	case tabs && strings.Contains(text, "\t"):
		return '\t', nil
	case tabs:
		return 0, &TableError{"a .tsv file has no tab between its cells; " + nameSeparator}
	}
	var fitting, broken []int
	for i, separator := range tableSeparators {
		records, err := readRecords(text, separator.comma, separatorRecords)
		if len(records) == 0 || len(records[0]) < 2 || !sameLength(records) {
			continue
		}
		if err != nil {
			broken = append(broken, i)
			continue
		}
		fitting = append(fitting, i)
	}
	if len(fitting) == 0 {
		fitting = broken // The error of a quote says more than that nothing fits.
	}
	switch len(fitting) {
	case 0:
		return 0, &TableError{fmt.Sprintf("no separator gives the first %d records the same number of cells, at least two; %s", separatorRecords, nameSeparator)}
	case 1:
		return tableSeparators[fitting[0]].comma, nil
	}
	names := make([]string, len(fitting))
	for i, at := range fitting {
		names[i] = tableSeparators[at].name
	}
	last := len(names) - 1
	return 0, &TableError{fmt.Sprintf("%s and %s both fit as separator; %s", strings.Join(names[:last], ", "), names[last], nameSeparator)}
}

func sameLength(records [][]string) bool {
	for _, record := range records {
		if len(record) != len(records[0]) {
			return false
		}
	}
	return true
}

// readRecords reads up to limit records, or all with a negative limit, and those before an
// error. Quotes are read strictly: the lenient way of the package takes all rows after an
// open quote for one cell and reports nothing.
func readRecords(text string, comma rune, limit int) ([][]string, error) {
	r := newReader(text, comma)
	var records [][]string
	for len(records) != limit {
		record, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return records, err
		}
		records = append(records, record)
	}
	return records, nil
}

func newReader(text string, comma rune) *csv.Reader {
	r := csv.NewReader(strings.NewReader(text))
	r.Comma = comma
	r.FieldsPerRecord = -1
	return r
}

// recordError names the line of the file on which the record with the error starts.
func recordError(err error, before int) error {
	var parse *csv.ParseError
	if !errors.As(err, &parse) {
		return fmt.Errorf("extractor: table: %w", err)
	}
	line := parse.StartLine + before
	if errors.Is(err, csv.ErrBareQuote) {
		return &TableError{fmt.Sprintf("the row that starts on line %d has a quote inside a cell that does not start with one; put the cell in quotes and double the quote", line)}
	}
	return &TableError{fmt.Sprintf("the row that starts on line %d has a quote that does not end, or text after its end", line)}
}

func hasText(row []string) bool {
	return slices.ContainsFunc(row, func(cell string) bool { return strings.TrimSpace(cell) != "" })
}

// columnNames returns a name for every column. A missing name is the position of the column,
// and a repeated one gets its position too.
func columnNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		if strings.TrimSpace(name) == "" {
			name = fmt.Sprintf("column %d", i+1)
		}
		for seen[strings.TrimSpace(name)] {
			name += fmt.Sprintf(" (column %d)", i+1)
		}
		seen[strings.TrimSpace(name)] = true
		names[i] = name
	}
	return names
}

// addNamedSize adds the size of a table with the name of the column in front of every cell to
// that of the tables before it in the same file.
func addNamedSize(size int, records [][]string) (int, error) {
	for _, row := range records[1:] {
		for i, cell := range row {
			if cell != "" {
				size += len(records[0][i]) + len(cell)
			}
		}
		if size > maxNamedTableBytes {
			return size, &TableError{"the names of the columns are too long for a table with this many cells; shorten them or split the file"}
		}
	}
	return size, nil
}
