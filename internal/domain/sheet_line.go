package domain

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// sheetLineWeight is the share of the line in the vector of a chunk with rows. It was measured
// with the text and the place of the line, so none of them changes alone.
const sheetLineWeight = 0.30

// SheetLine is what stands beside the text of a chunk with rows of a workbook.
type SheetLine struct {
	// Text holds the name of the sheet and the titles of the table. It can be the start of them.
	Text string
	// Chunk is the index of the first chunk with the sheet and the titles in front of the table.
	Chunk int
}

// maxTableHeadingBytes bounds a text that a response repeats on every chunk and citation of a table.
const maxTableHeadingBytes = 1024

// TableHeading returns the sheet and the titles of the table that a chunk belongs to, as a response
// shows them. It is empty for a chunk without them. One that is too long ends between two words, or in a
// word that takes more than half of it, as in a script without spaces.
func (c Chunk) TableHeading() string {
	if c.SheetLine == nil {
		return ""
	}
	text := c.SheetLine.Text
	if len(text) <= maxTableHeadingBytes {
		return text
	}
	const more = "…"
	end := maxTableHeadingBytes - len(more)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	heading := text[:end]
	if space := strings.LastIndexByte(heading, ' '); space > end/2 && text[end] != ' ' {
		heading = heading[:space]
	}
	return strings.TrimRight(heading, " ") + more
}

var errNoSheetLineVector = errors.New("domain: the vectors of a chunk and of the line of its sheet cannot be mixed")

// MixSheetLine returns the vector that is stored for a chunk whose own vector is chunk and whose
// line has the vector line. It changes neither of them.
func MixSheetLine(chunk, line []float32) ([]float32, error) {
	chunkLength, lineLength := vectorLength(chunk), vectorLength(line)
	if len(chunk) != len(line) || !usableLength(chunkLength) || !usableLength(lineLength) {
		return nil, errNoSheetLineVector
	}
	sum, squares := make([]float64, len(chunk)), 0.0
	for i := range sum {
		sum[i] = float64(chunk[i])/chunkLength + sheetLineWeight*float64(line[i])/lineLength
		squares += sum[i] * sum[i]
	}
	length, mixed := math.Sqrt(squares), make([]float32, len(sum))
	for i, value := range sum {
		mixed[i] = float32(value / length)
	}
	return mixed, nil
}

func vectorLength(vector []float32) float64 {
	squares := 0.0
	for _, value := range vector {
		squares += float64(value) * float64(value)
	}
	return math.Sqrt(squares)
}

func usableLength(length float64) bool { return length > 0 && !math.IsInf(length, 0) }

// MixSheetLines gives each chunk with a line the vector that is stored for it, and marks it in mixed.
// The chunks are all those of a document, with the vectors of their texts. Those that are marked
// before have their stored vector already and stay as they are.
func MixSheetLines(chunks []Chunk, mixed []bool) error {
	positions := make(map[int]int)
	for i, chunk := range chunks {
		if chunk.SheetLine == nil {
			positions[chunk.Index] = i
		}
	}
	for i := range chunks {
		line := chunks[i].SheetLine
		if line == nil || mixed[i] {
			continue
		}
		position, ok := positions[line.Chunk]
		if !ok {
			return fmt.Errorf("%w: chunk %d has no chunk with its line", errNoSheetLineVector, chunks[i].Index)
		}
		vector, err := MixSheetLine(chunks[i].Embedding, chunks[position].Embedding)
		if err != nil {
			return fmt.Errorf("%w: chunk %d", err, chunks[i].Index)
		}
		chunks[i].Embedding, mixed[i] = vector, true
	}
	return nil
}
