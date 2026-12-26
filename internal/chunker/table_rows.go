package chunker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/textutil"
)

const (
	tableChunkVersion = "quarry.chunk.table.v1\x00"
	sheetChunkVersion = "quarry.chunk.sheet.v1\x00"
	cellSeparator     = " | "

	// linedChunkVersion stands in the IDs of chunks whose vectors and words hold the line of their
	// sheet. Another way to put the line in needs another version, because a reindex knows a vector
	// by its ID.
	linedChunkVersion = "quarry.chunk.sheetline.v1\x00"

	// maxTableChunks bounds the chunks of a document whose text is a table.
	maxTableChunks = 25_000
)

var errTableChunkCount = domain.Permanent(fmt.Errorf("the rows would become more than %d chunks; divide the file or raise CHUNK_TOKEN_SIZE", maxTableChunks))

// ChunkTable cuts the stored text of a table between its rows. Every chunk holds whole rows, one
// in each line, with the name of its column in front of every cell. Empty cells are left out, and
// rows do not overlap. Only a row that does not fit into one chunk is divided, between its cells,
// and each part starts with the first cell of the row.
func (c *Chunker) ChunkTable(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	rows, err := domain.ParseTable(text)
	if err != nil {
		return nil, domain.Permanent(err)
	}
	if len(rows) < 2 {
		return nil, nil
	}
	return c.cutTables(ctx, docID, tableChunkVersion, []domain.SheetTable{{Rows: rows}}, profile)
}

// ChunkSheets cuts the stored text of a workbook. The name of the sheet and the titles are chunks
// of their own in front of each table, whose rows are cut as by ChunkTable. No chunk has rows of
// two tables. Rows are counted through all tables. Each chunk with rows also gets the name and the
// titles as its line, which is not in its text.
func (c *Chunker) ChunkSheets(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	tables, err := domain.ParseSheets(text)
	if err != nil {
		return nil, domain.Permanent(err)
	}
	return c.cutTables(ctx, docID, sheetChunkVersion, tables, profile)
}

func (c *Chunker) cutTables(ctx context.Context, docID domain.DocumentID, version string, tables []domain.SheetTable, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	cut := tableCut{ctx: ctx, chunker: c, profile: profile, bytes: MaxChunkBytes}
	if profile != nil {
		var bytes int
		if bytes, cut.chars = profile.SplitLimits(); bytes > 0 {
			cut.bytes = min(bytes, MaxChunkBytes)
		}
		version = fmt.Sprintf("%s%s\x00%d\x00", version, profile.Fingerprint(), c.chunkSize)
	}
	total := 0
	for _, table := range tables {
		if err := cut.table(table, total, c.chunkSize); err != nil {
			return nil, err
		}
		total += max(len(table.Rows)-1, 0)
	}
	chunks := make([]domain.Chunk, len(cut.parts))
	hasRows := func(part tablePart) bool { return part.first > 0 }
	start, end := slices.IndexFunc(cut.parts, hasRows), total // Rows without text belong to the chunk before them.
	for i, part := range slices.Backward(cut.parts) {
		chunks[i] = makeChunk(docID, i, part.text, version)
		if !hasRows(part) {
			continue
		}
		if line := part.line; line != nil {
			chunks[i].SheetLine = line
			chunks[i].ID = domain.ChunkID(chunkID(linedChunkVersion+cut.parts[line.Chunk].text+"\x00"+line.Text+"\x00"+string(chunks[i].ID), i))
		}
		first := part.first
		if i == start {
			first = 1
		}
		chunks[i].TableRows = &domain.TableRows{First: first, Last: max(part.first, end)}
		end = part.first - 1
	}
	return chunks, nil
}

// numberedRow is a row, or some cells of one, with its position in the table.
type numberedRow struct {
	number int
	cells  []string
}

// tablePart is the text of a chunk with the number of its first row, or 0 if it has none, and the
// line of its table.
type tablePart struct {
	text  string
	first int
	line  *domain.SheetLine
}

// tableCut collects the chunks of all tables of a document.
type tableCut struct {
	ctx     context.Context
	chunker *Chunker
	profile *embeddinginput.Profile
	names   []string
	line    *domain.SheetLine // Of the table that is cut.
	bytes   int               // The most bytes of a chunk.
	chars   int               // The most characters of a chunk, or 0.
	columns map[int][]string  // The names for chunks of up to so many tokens; see columnsFor.
	parts   []tablePart
}

// table cuts one table, whose rows are counted after so many others.
func (t *tableCut) table(table domain.SheetTable, before, tokens int) error {
	title, head := titleOf(table), len(t.parts)
	if title != "" {
		if err := t.addTitle(title, tokens); err != nil {
			return err
		}
	}
	if len(table.Rows) < 2 {
		return nil
	}
	t.line = nil
	if line, err := t.quarter(title, tokens); err != nil {
		return err
	} else if line != "" && !t.chunker.withoutLines {
		t.line = &domain.SheetLine{Text: line, Chunk: head}
	}
	for _, row := range table.Rows {
		for i, cell := range row {
			row[i] = strings.ReplaceAll(textutil.NormalizeCell(cell), "|", `\|`)
		}
	}
	t.names, t.columns = table.Rows[0], make(map[int][]string)
	rows := make([]numberedRow, len(table.Rows)-1)
	for i, cells := range table.Rows[1:] {
		rows[i] = numberedRow{number: before + i + 1, cells: cells}
	}
	return t.rows(rows, tokens)
}

// titleOf returns the name of the sheet and the lines above a table in one line.
func titleOf(table domain.SheetTable) string {
	titles := make([]string, 0, len(table.Titles))
	for _, title := range table.Titles {
		if title = textutil.NormalizeCell(title); title != "" {
			titles = append(titles, title)
		}
	}
	name, text := textutil.NormalizeCell(table.Name), strings.Join(titles, cellSeparator)
	if name != "" && text != "" {
		return name + ": " + text
	}
	return name + text
}

// addTitle adds a title as chunks without rows.
func (t *tableCut) addTitle(title string, tokens int) error {
	pieces, err := t.pieces(title, tokens, t.bytes, t.chars)
	if err != nil {
		return err
	}
	for _, piece := range pieces {
		added, err := t.addChunk(tablePart{text: piece})
		if err == nil && !added {
			err = t.addTitle(piece, tokens/2)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// textSize is what counts against the limits of a chunk.
type textSize struct {
	tokens       tokenEstimate
	bytes, chars int
}

func sizeOf(text string) textSize {
	return textSize{measureTokens(text), len(text), utf8.RuneCountInString(text)}
}

// and returns the size of two texts with white space of so many bytes between them.
func (s textSize) and(spaces int, next textSize) textSize {
	return textSize{s.tokens.append(next.tokens, true), s.bytes + spaces + next.bytes, s.chars + spaces + next.chars}
}

func (t *tableCut) fits(size textSize, tokens int) bool {
	return size.tokens.count() <= tokens && size.bytes <= t.bytes && (t.chars == 0 || size.chars <= t.chars)
}

// columnsFor returns the names of the columns for chunks of up to so many tokens. A name takes at
// most a quarter of a chunk, so that a cell always has room next to it.
func (t *tableCut) columnsFor(tokens int) ([]string, error) {
	if known := t.columns[tokens]; known != nil {
		return known, nil
	}
	columns := make([]string, len(t.names))
	for i, name := range t.names {
		start, err := t.quarter(name, tokens)
		if err != nil {
			return nil, err
		}
		columns[i] = start
	}
	t.columns[tokens] = columns
	return columns, nil
}

// quarter returns a name, or its start if it takes more than a quarter of a chunk.
func (t *tableCut) quarter(name string, tokens int) (string, error) {
	size := sizeOf(name)
	if 4*size.tokens.count() > tokens || 4*size.bytes > t.bytes || 4*size.chars > t.chars && t.chars > 0 {
		return t.startOf(name, tokens/4-1)
	}
	return name, nil
}

// startOf returns the start of a name that is too long, or nothing if there is no room for it.
func (t *tableCut) startOf(name string, tokens int) (string, error) {
	for ; tokens >= 2; tokens /= 2 {
		chunks, _, err := (&Chunker{chunkSize: tokens}).chunkNormalized(t.ctx, "", name, nil, "")
		if err != nil {
			return "", err
		}
		start := chunks[0].Text + "…"
		if 4*len(start) <= t.bytes && (t.chars == 0 || 4*utf8.RuneCountInString(start) <= t.chars) {
			return start, nil
		}
	}
	return "", nil
}

// rows cuts consecutive rows into chunks of up to so many tokens.
func (t *tableCut) rows(rows []numberedRow, tokens int) error {
	if tokens < 2 {
		return errEmbeddingChunkBoundary
	}
	columns, err := t.columnsFor(tokens)
	if err != nil {
		return err
	}
	var lines []string
	var group []numberedRow
	var size textSize
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		text, whole := strings.Join(lines, "\n"), group
		lines, group = nil, nil
		return t.add(text, whole, tokens)
	}
	for _, row := range rows {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		filled := filledColumns(row.cells)
		if len(filled) == 0 {
			continue
		}
		line := part(columns, row.cells, filled)
		lineSize := sizeOf(line)
		if len(group) > 0 {
			if next := size.and(1, lineSize); t.fits(next, tokens) {
				lines, group, size = append(lines, line), append(group, row), next
				continue
			}
			if err := flush(); err != nil {
				return err
			}
		}
		if !t.fits(lineSize, tokens) {
			if err := t.divide(columns, row, tokens); err != nil {
				return err
			}
			continue
		}
		lines, group, size = append(lines, line), append(group, row), lineSize
	}
	return flush()
}

func filledColumns(row []string) []int {
	var filled []int
	for i, cell := range row {
		if cell != "" {
			filled = append(filled, i)
		}
	}
	return filled
}

// part returns some cells of a row in one line, each behind the name of its column.
func part(columns, row []string, cells []int) string {
	parts := make([]string, len(cells))
	for i, cell := range cells {
		parts[i] = row[cell]
		if columns[cell] != "" {
			parts[i] = columns[cell] + ": " + row[cell]
		}
	}
	return strings.Join(parts, cellSeparator)
}

// cellSeparatorSize is the size of the separator without the white space around it.
var cellSeparatorSize = sizeOf(strings.TrimSpace(cellSeparator))

// andCell returns the size of a part with one more cell.
func (s textSize) andCell(cell textSize) textSize {
	return s.and(1, cellSeparatorSize).and(1, cell)
}

// divide cuts one row between its cells. Every part starts with the first cell of the row, which
// mostly tells what the row is about, unless that cell takes more than a quarter of the chunk.
func (t *tableCut) divide(columns []string, row numberedRow, tokens int) error {
	filled := filledColumns(row.cells)
	first := filled[0]
	firstSize := sizeOf(part(columns, row.cells, []int{first}))
	repeated := t.fits(firstSize, tokens/4)
	var cells []int
	var size textSize
	for _, cell := range filled {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		cellSize := sizeOf(part(columns, row.cells, []int{cell}))
		if len(cells) > 0 {
			if next := size.andCell(cellSize); t.fits(next, tokens) {
				cells, size = append(cells, cell), next
				continue
			}
			if err := t.addPart(columns, row, cells, tokens); err != nil {
				return err
			}
		}
		withFirst := firstSize.andCell(cellSize)
		switch {
		case repeated && cell != first && t.fits(withFirst, tokens):
			cells, size = []int{first, cell}, withFirst
		case t.fits(cellSize, tokens):
			cells, size = []int{cell}, cellSize
		default:
			cells = nil
			if err := t.cutCell(columns, row, first, cell, repeated, tokens); err != nil {
				return err
			}
		}
	}
	if len(cells) == 0 {
		return nil
	}
	return t.addPart(columns, row, cells, tokens)
}

// addPart adds some cells of a row as a chunk.
func (t *tableCut) addPart(columns []string, row numberedRow, cells []int, tokens int) error {
	alone := make([]string, len(row.cells))
	for _, cell := range cells {
		alone[cell] = row.cells[cell]
	}
	return t.add(part(columns, alone, cells), []numberedRow{{row.number, alone}}, tokens)
}

// cutCell cuts a cell that is longer than a chunk like text, with its name in every part.
func (t *tableCut) cutCell(columns []string, row numberedRow, first, cell int, repeated bool, tokens int) error {
	ways := [][]int{{cell}}
	if repeated && cell != first {
		ways = [][]int{{first, cell}, {cell}}
	}
	piece := make([]string, len(row.cells))
	for _, cells := range ways {
		piece[first], piece[cell] = row.cells[first], ""
		around := sizeOf(part(columns, piece, cells))
		room := tokens - around.tokens.count()
		if room < max(2, tokens/4) {
			continue
		}
		texts, err := t.pieces(row.cells[cell], room, t.bytes-around.bytes, t.chars-around.chars)
		if err != nil {
			return err
		}
		for _, text := range texts {
			piece[cell] = text
			if err := t.addPart(columns, numberedRow{row.number, piece}, cells, tokens); err != nil {
				return err
			}
		}
		return nil
	}
	return errEmbeddingChunkBoundary
}

// pieces cuts a text into pieces of up to so many tokens, bytes and characters.
func (t *tableCut) pieces(text string, tokens, bytes, chars int) ([]string, error) {
	for ; tokens >= 2; tokens /= 2 {
		cutter := &Chunker{chunkSize: tokens, overlap: min(t.chunker.overlap, tokens/2)}
		chunks, _, err := cutter.chunkNormalized(t.ctx, "", text, nil, "")
		if err != nil {
			return nil, err
		}
		pieces, fit := make([]string, len(chunks)), true
		for i, chunk := range chunks {
			pieces[i] = chunk.Text
			fit = fit && len(chunk.Text) <= bytes && (t.chars == 0 || utf8.RuneCountInString(chunk.Text) <= chars)
		}
		if fit {
			return pieces, nil
		}
	}
	return nil, errEmbeddingChunkBoundary
}

// add adds the text of these rows as a chunk. If the embedding model takes less than the
// estimate says, the rows are cut again for half of the tokens.
func (t *tableCut) add(text string, rows []numberedRow, tokens int) error {
	added, err := t.addChunk(tablePart{text, rows[0].number, t.line})
	if err == nil && !added {
		return t.rows(rows, tokens/2)
	}
	return err
}

// addChunk adds one chunk and reports whether the embedding model takes its text.
func (t *tableCut) addChunk(chunk tablePart) (bool, error) {
	if t.profile != nil {
		err := t.profile.Allows(t.ctx, chunk.text)
		if errors.Is(err, embeddinginput.ErrInputLimit) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if len(t.parts) == maxTableChunks {
		return false, errTableChunkCount
	}
	t.parts = append(t.parts, chunk)
	return true, nil
}
