package chunker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/textutil"
)

const (
	tableChunkVersion = "quarry.chunk.table.v1\x00"
	cellSeparator     = " | "
)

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
	for _, row := range rows {
		for i, cell := range row {
			row[i] = strings.ReplaceAll(textutil.NormalizeCell(cell), "|", `\|`)
		}
	}
	cut := tableCut{ctx: ctx, chunker: c, profile: profile, names: rows[0], bytes: MaxChunkBytes, columns: make(map[int][]string)}
	version := tableChunkVersion
	if profile != nil {
		var bytes int
		if bytes, cut.chars = profile.SplitLimits(); bytes > 0 {
			cut.bytes = min(bytes, MaxChunkBytes)
		}
		version = fmt.Sprintf("%s%s\x00%d\x00", version, profile.Fingerprint(), c.chunkSize)
	}
	if err := cut.rows(rows[1:], c.chunkSize); err != nil {
		return nil, err
	}
	chunks := make([]domain.Chunk, len(cut.texts))
	for i, text := range cut.texts {
		chunks[i] = makeChunk(docID, i, text, version)
	}
	return chunks, nil
}

// tableCut collects the chunks of one table.
type tableCut struct {
	ctx     context.Context
	chunker *Chunker
	profile *embeddinginput.Profile
	names   []string
	bytes   int              // The most bytes of a chunk.
	chars   int              // The most characters of a chunk, or 0.
	columns map[int][]string // The names for chunks of up to so many tokens; see columnsFor.
	texts   []string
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
		size := sizeOf(name)
		if 4*size.tokens.count() > tokens || 4*size.bytes > t.bytes || 4*size.chars > t.chars && t.chars > 0 {
			start, err := t.startOf(name, tokens/4-1)
			if err != nil {
				return nil, err
			}
			name = start
		}
		columns[i] = name
	}
	t.columns[tokens] = columns
	return columns, nil
}

// startOf returns the start of a name that is too long, or nothing if there is no room for it.
func (t *tableCut) startOf(name string, tokens int) (string, error) {
	for ; tokens >= 2; tokens /= 2 {
		chunks, _, err := (&Chunker{chunkSize: tokens}).chunkNormalized(t.ctx, "", name, nil, "", nil)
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
func (t *tableCut) rows(rows [][]string, tokens int) error {
	if tokens < 2 {
		return errEmbeddingChunkBoundary
	}
	columns, err := t.columnsFor(tokens)
	if err != nil {
		return err
	}
	var lines []string
	var group [][]string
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
		filled := filledColumns(row)
		if len(filled) == 0 {
			continue
		}
		line := part(columns, row, filled)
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
func (t *tableCut) divide(columns, row []string, tokens int) error {
	filled := filledColumns(row)
	first := filled[0]
	firstSize := sizeOf(part(columns, row, []int{first}))
	repeated := t.fits(firstSize, tokens/4)
	var cells []int
	var size textSize
	for _, cell := range filled {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		cellSize := sizeOf(part(columns, row, []int{cell}))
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
func (t *tableCut) addPart(columns, row []string, cells []int, tokens int) error {
	alone := make([]string, len(row))
	for _, cell := range cells {
		alone[cell] = row[cell]
	}
	return t.add(part(columns, row, cells), [][]string{alone}, tokens)
}

// cutCell cuts a cell that is longer than a chunk like text, with its name in every part.
func (t *tableCut) cutCell(columns, row []string, first, cell int, repeated bool, tokens int) error {
	ways := [][]int{{cell}}
	if repeated && cell != first {
		ways = [][]int{{first, cell}, {cell}}
	}
	piece := make([]string, len(row))
	for _, cells := range ways {
		piece[first], piece[cell] = row[first], ""
		around := sizeOf(part(columns, piece, cells))
		room := tokens - around.tokens.count()
		if room < max(2, tokens/4) {
			continue
		}
		texts, err := t.pieces(row[cell], room, t.bytes-around.bytes, t.chars-around.chars)
		if err != nil {
			return err
		}
		for _, text := range texts {
			piece[cell] = text
			if err := t.addPart(columns, piece, cells, tokens); err != nil {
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
		chunks, _, err := cutter.chunkNormalized(t.ctx, "", text, nil, "", nil)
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
func (t *tableCut) add(text string, rows [][]string, tokens int) error {
	if t.profile != nil {
		err := t.profile.Allows(t.ctx, text)
		if errors.Is(err, embeddinginput.ErrInputLimit) {
			return t.rows(rows, tokens/2)
		}
		if err != nil {
			return err
		}
		if len(t.texts) == maxProfileChunks {
			return errEmbeddingChunkCount
		}
	}
	t.texts = append(t.texts, text)
	return nil
}
