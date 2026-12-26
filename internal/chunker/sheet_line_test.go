package chunker

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func lines(chunks []domain.Chunk) []domain.SheetLine {
	out := make([]domain.SheetLine, len(chunks))
	for i, chunk := range chunks {
		if chunk.SheetLine != nil {
			out[i] = *chunk.SheetLine
		}
	}
	return out
}

func TestRowsOfAWorkbookHaveTheLineOfTheirTable(t *testing.T) {
	chunks := sheetChunks(t, NewChunker(512, 64), []domain.SheetTable{
		{Name: "Info", Titles: []string{"About this file"}},
		{Name: "Prices", Titles: []string{"As of | 2024", "in CHF"}, Rows: [][]string{{"Article", "Price"}, {"A17", "5"}}},
		{Name: "Shops", Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
		{Rows: [][]string{{"Town", "Staff"}, {"Bern", "9"}}},
	}, nil)
	require.Equal(t, []domain.SheetLine{
		{}, {}, {Text: "Prices: As of | 2024 | in CHF", Chunk: 1}, {}, {Text: "Shops", Chunk: 3}, {},
	}, lines(chunks))
	require.NotContains(t, chunks[2].Text, "Prices")
}

func TestALongTitleGivesItsStartAndTheFirstChunk(t *testing.T) {
	c := NewChunker(64, 8)
	title := strings.TrimSpace(strings.Repeat("turnover of all shops ", 40))
	chunks := sheetChunks(t, c, []domain.SheetTable{
		{Name: "Notes", Titles: []string{"nothing"}},
		{Name: "2023", Titles: []string{title}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
	}, nil)
	last := chunks[len(chunks)-1]
	require.Greater(t, last.Index, 2, "the title takes several chunks")
	require.Equal(t, 1, last.SheetLine.Chunk)
	line, cut := strings.CutSuffix(last.SheetLine.Text, "…")
	require.True(t, cut)
	require.True(t, strings.HasPrefix("2023: "+title, line+" "), "the line ends between two words")
	require.LessOrEqual(t, 4*EstimateTokens(line), 64)
}

func TestTheLineChangesTheIDsOfRowsOnly(t *testing.T) {
	table := func(name, title string) []domain.SheetTable {
		return []domain.SheetTable{{Name: name, Titles: []string{title}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}}}
	}
	c := NewChunker(512, 64)
	first, other := sheetChunks(t, c, table("2023", "Shops"), nil), sheetChunks(t, c, table("2024", "Shops"), nil)
	require.Equal(t, first[1].Text, other[1].Text)
	require.NotEqual(t, first[1].ID, other[1].ID, "another line is another vector")

	// Values of the release before the lines.
	require.Equal(t, domain.ChunkID("892933325ff8ee5f2f1cb6b8a82c6bf1"), first[0].ID)
	require.NotEqual(t, domain.ChunkID("66179e8fc315bb2db59fc3ae73b07bfe"), first[1].ID)
	bare := sheetChunks(t, c, []domain.SheetTable{{Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}}}, nil)
	require.Nil(t, bare[0].SheetLine)
	require.Equal(t, domain.ChunkID("892933325ff8ee5f2f1cb6b8a82c6bf1"), bare[0].ID)
}

// Two long titles that start alike have one line, but another first chunk and so another vector.
func TestTheIDHoldsTheChunkWithTheTitle(t *testing.T) {
	id := func(end string) (domain.ChunkID, string) {
		chunks := sheetChunks(t, NewChunker(64, 8), []domain.SheetTable{{
			Name: "S", Titles: []string{strings.Repeat("word ", 25) + end}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}},
		}}, nil)
		last := chunks[len(chunks)-1]
		return last.ID, last.SheetLine.Text
	}
	a, lineA := id("north")
	b, lineB := id("south")
	require.Equal(t, lineA, lineB)
	require.NotEqual(t, a, b)
}

// Another chunk size can cut the line of a title that is still one chunk. The words then differ.
func TestTheIDHoldsTheLine(t *testing.T) {
	table := []domain.SheetTable{{
		Name: "S", Titles: []string{strings.TrimSpace(strings.Repeat("word ", 60))}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}},
	}}
	small, large := sheetChunks(t, NewChunker(128, 8), table, nil), sheetChunks(t, NewChunker(512, 8), table, nil)
	require.Len(t, small, 2)
	require.Equal(t, small[0], large[0])
	require.NotEqual(t, small[1].SheetLine, large[1].SheetLine)
	require.NotEqual(t, small[1].ID, large[1].ID)
}

func TestWithoutSheetLinesCutsAsBefore(t *testing.T) {
	tables := []domain.SheetTable{{Name: "2023", Titles: []string{"Shops"}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}}}
	chunks := sheetChunks(t, NewChunker(512, 64).WithoutSheetLines(), tables, nil)
	require.Nil(t, chunks[1].SheetLine)
	require.Equal(t, domain.ChunkID("66179e8fc315bb2db59fc3ae73b07bfe"), chunks[1].ID)
}
