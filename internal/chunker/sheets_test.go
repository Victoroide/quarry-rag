package chunker

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func sheetChunks(t testing.TB, c *Chunker, tables []domain.SheetTable, profile *embeddinginput.Profile) []domain.Chunk {
	t.Helper()
	chunks, err := c.ChunkSheets(t.Context(), "book", domain.FormatSheets(tables), profile)
	require.NoError(t, err)
	total, next := 0, 1
	for _, table := range tables {
		total += max(len(table.Rows)-1, 0)
	}
	ids := make(map[domain.ChunkID]bool)
	for i, chunk := range chunks {
		require.Equal(t, i, chunk.Index)
		require.False(t, ids[chunk.ID], "chunk IDs repeat")
		ids[chunk.ID] = true
		require.LessOrEqual(t, EstimateTokens(chunk.Text), c.chunkSize)
		require.LessOrEqual(t, len(chunk.Text), MaxChunkBytes)
		if rows := chunk.TableRows; rows != nil {
			require.True(t, rows.First == next || rows.First == next-1, "rows %+v after row %d", rows, next-1)
			require.LessOrEqual(t, rows.First, rows.Last)
			next = rows.Last + 1
		}
	}
	require.Equal(t, total, next-1, "the chunks have to cover all rows")
	return chunks
}

func TestChunkSheetsCountsRowsThroughAllTables(t *testing.T) {
	chunks := sheetChunks(t, NewChunker(512, 64), []domain.SheetTable{
		{Name: "Info", Titles: []string{"About this file", "Call us"}},
		{Name: "Prices", Titles: []string{"As of | 2024"}, Rows: [][]string{{"Article", "Price"}, {"A17", "5"}, {"A18", "6"}}},
		{Name: "Shops", Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
		{Name: "Notes", Titles: []string{"End"}},
	}, nil)
	texts, rows := make([]string, len(chunks)), make([]*domain.TableRows, len(chunks))
	for i, chunk := range chunks {
		texts[i], rows[i] = chunk.Text, chunk.TableRows
	}
	require.Equal(t, []string{
		"Info: About this file | Call us",
		"Prices: As of | 2024",
		"Article: A17 | Price: 5\nArticle: A18 | Price: 6",
		"Shops",
		"Town: Aach | Staff: 7",
		"Notes: End",
	}, texts)
	require.Equal(t, []*domain.TableRows{nil, nil, {First: 1, Last: 2}, nil, {First: 3, Last: 3}, nil}, rows)
}

// The rows of a workbook are cut as those of a file with the same table, however long its title is.
func TestChunkSheetsCutsRowsLikeAFile(t *testing.T) {
	long := strings.Repeat("a long note about this article ", 60)
	profile := testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", 40)
	for name, p := range map[string]*embeddinginput.Profile{"estimate": nil, "profile": profile} {
		for _, rows := range [][][]string{priceList(60), {{"Article", "Note", "Price"}, {"A17", long, "5"}, {"A18", "", "6"}}} {
			c := NewChunker(64, 8)
			file, err := c.ChunkTable(t.Context(), "file", domain.FormatTable(rows), p)
			require.NoError(t, err)
			require.Greater(t, len(file), 3, name)
			var title strings.Builder
			var cut []domain.Chunk
			for _, chunk := range sheetChunks(t, c, []domain.SheetTable{{Name: "Prices", Titles: []string{words("word", 300)}, Rows: rows}}, p) {
				if chunk.TableRows == nil {
					require.Empty(t, cut, "%s: a title below its rows", name)
					title.WriteString(chunk.Text + " ")
					continue
				}
				cut = append(cut, chunk)
			}
			require.Len(t, cut, len(file), name)
			for i := range file {
				require.Equal(t, file[i].Text, cut[i].Text, name)
				require.Equal(t, file[i].TableRows, cut[i].TableRows, name)
			}
			require.True(t, strings.HasPrefix(title.String(), "Prices: "), name)
			for _, word := range strings.Fields(words("word", 300)) {
				require.Contains(t, title.String(), word+" ", name)
			}
		}
	}
}

// The titles of a workbook count against the limit of the chunks too.
func TestChunkSheetsOfTooManyTables(t *testing.T) {
	tables := make([]domain.SheetTable, maxTableChunks)
	for i := range tables {
		tables[i].Name = fmt.Sprintf("S%d", i)
	}
	require.Len(t, sheetChunks(t, NewChunker(512, 0), tables, nil), maxTableChunks)
	for name, table := range map[string]domain.SheetTable{"title": {Name: "End"}, "rows": {Rows: priceList(1)}} {
		more := slices.Concat(tables, []domain.SheetTable{table})
		_, err := NewChunker(512, 0).ChunkSheets(t.Context(), "book", domain.FormatSheets(more), nil)
		require.ErrorIs(t, err, errTableChunkCount, name)
		require.ErrorIs(t, err, domain.ErrPermanent, name)
	}
}

func TestChunkSheetsRefusesWhatItCannotRead(t *testing.T) {
	_, err := NewChunker(512, 64).ChunkSheets(t.Context(), "book", "a\tb\n1\t2", nil)
	require.ErrorIs(t, err, domain.ErrPermanent)
}
