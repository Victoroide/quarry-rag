package chunker

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func tableTexts(t testing.TB, c *Chunker, rows [][]string, profile *embeddinginput.Profile) []string {
	t.Helper()
	chunks, err := c.ChunkTable(t.Context(), "table", domain.FormatTable(rows), profile)
	require.NoError(t, err)
	ids := make(map[domain.ChunkID]bool)
	var texts []string
	for i, chunk := range chunks {
		// The chunks cover every row, in order and without a gap.
		span := chunk.TableRows
		require.LessOrEqual(t, span.First, span.Last)
		if i == 0 {
			require.Equal(t, 1, span.First)
		} else {
			before := chunks[i-1].TableRows
			require.True(t, span.First == before.Last+1 || span.First == before.Last, "%v follows %v", span, before)
		}
		if i == len(chunks)-1 {
			require.Equal(t, len(rows)-1, span.Last)
		}
		require.Equal(t, i, chunk.Index)
		require.False(t, ids[chunk.ID], "chunk IDs repeat")
		ids[chunk.ID] = true
		require.LessOrEqual(t, EstimateTokens(chunk.Text), c.chunkSize)
		require.LessOrEqual(t, len(chunk.Text), MaxChunkBytes)
		require.Equal(t, EstimateTokens(chunk.Text), chunk.TokenCount)
		texts = append(texts, chunk.Text)
	}
	return texts
}

func priceList(rows int) [][]string {
	table := [][]string{{"Article", "Product", "Net price", "Gross price"}}
	for i := range rows {
		table = append(table, []string{fmt.Sprintf("A-%d", i), "Valve, brass", fmt.Sprintf("%d,50", i), fmt.Sprintf("%d,10", i+1)})
	}
	return table
}

func TestChunkTableNamesEveryCell(t *testing.T) {
	rows := [][]string{{"Article", "Note", "Net\nprice"}, {"A17", "", "16,50"}, {"A18", "a|b\n\nc"}, {" ", ""}, {"", "", "7"}}
	require.Equal(t, []string{"Article: A17 | Net price: 16,50\nArticle: A18 | Note: a\\|b c\nNet price: 7"},
		tableTexts(t, NewChunker(512, 64), rows, nil))
}

// Every row stands whole in exactly one chunk, together with the names of its columns.
func TestChunkTableKeepsRowsWhole(t *testing.T) {
	table := priceList(300)
	for _, size := range []int{40, 100, 512} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			texts := tableTexts(t, NewChunker(size, size/8), table, nil)
			require.Greater(t, len(texts), 1)
			var lines []string
			for _, text := range texts {
				for _, name := range table[0] {
					require.Contains(t, text, name)
				}
				lines = append(lines, strings.Split(text, "\n")...)
			}
			require.Len(t, lines, 300)
			for i, line := range lines {
				for _, cell := range table[i+1] {
					require.Contains(t, line, cell)
				}
			}
		})
	}
}

// A chunk takes every row that still fits.
func TestChunkTableFillsItsChunks(t *testing.T) {
	texts := tableTexts(t, NewChunker(100, 0), priceList(50), nil)
	for i, text := range texts[:len(texts)-1] {
		first, _, _ := strings.Cut(texts[i+1], "\n")
		require.Greater(t, EstimateTokens(text+"\n"+first), 100)
	}
}

// A row that is longer than a chunk is cut between two cells. Each part starts with the first
// cell of the row.
func TestChunkTableDividesALongRow(t *testing.T) {
	names, row := []string{"Article"}, []string{"A17"}
	for i := range 60 {
		names = append(names, fmt.Sprintf("Field %d", i))
		row = append(row, fmt.Sprintf("value-%d", i))
	}
	row[5] = ""
	texts := tableTexts(t, NewChunker(64, 8), [][]string{names, row, {"A18", "short"}}, nil)
	require.Greater(t, len(texts), 3)
	var found []string
	for _, text := range texts[:len(texts)-1] {
		require.NotContains(t, text, "\n")
		cells := strings.Split(text, " | ")
		require.Equal(t, "Article: A17", cells[0])
		found = append(found, cells[1:]...)
	}
	var want []string
	for i := range 60 {
		if i != 4 {
			want = append(want, fmt.Sprintf("Field %d: value-%d", i, i))
		}
	}
	require.Equal(t, want, found)
	require.Equal(t, "Article: A18 | Field 0: short", texts[len(texts)-1])
}

// The names of empty columns take no room.
func TestChunkTableOfManyEmptyColumns(t *testing.T) {
	names := make([]string, 400)
	for i := range names {
		names[i] = fmt.Sprintf("Column%d", i)
	}
	row := make([]string, 400)
	row[0], row[399] = "A17", "16,50"
	require.Equal(t, []string{"Column0: A17 | Column399: 16,50"}, tableTexts(t, NewChunker(64, 8), [][]string{names, row}, nil))
}

// A cell that is longer than a chunk is cut like text, and every part keeps its name.
func TestChunkTableCutsALongCell(t *testing.T) {
	long := words("w", 300)
	texts := tableTexts(t, NewChunker(64, 0), [][]string{{"Article", "Text", "Price"}, {"A17", long, "16,50"}}, nil)
	var got []string
	for _, text := range texts[1 : len(texts)-1] {
		require.Contains(t, text, "Article")
		require.Contains(t, text, "Text")
		require.Contains(t, text, "A17")
	}
	for _, text := range texts {
		for _, word := range strings.Fields(text) {
			if strings.HasPrefix(word, "w") {
				got = append(got, word)
			}
		}
	}
	require.Equal(t, strings.Fields(long), got)
	require.Contains(t, texts[len(texts)-1], "16,50")
	require.Contains(t, texts[len(texts)-1], "A17")
}

// Names never keep the values out of a chunk, whatever its size is.
func TestChunkTableOfAnySize(t *testing.T) {
	table := [][]string{
		{words("name", 80), strings.Repeat("長", 90), strings.Repeat("x", 500), "d"},
		{"one", "two", "three", "four"},
		{strings.Repeat("值", 40), words("v", 40), "", "5"},
	}
	for _, size := range []int{2, 3, 5, 8, 13, 30, 64, 200} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			all := strings.Join(tableTexts(t, NewChunker(size, size/8), table, nil), "\n")
			for _, value := range []string{"one", "two", "three", "four", "v39", "5"} {
				require.Contains(t, all, value)
			}
			require.GreaterOrEqual(t, strings.Count(all, "值"), 40)
		})
	}
}

func TestChunkTableCountsRows(t *testing.T) {
	long := []string{"A3", words("w", 60), "3"}
	blank := []string{"", " "}
	rows := [][]string{{"Article", "Text", "Price"}, blank, {"A1", "x", "1"}, {"A2", "x", "2"}, blank, long, blank, blank, {"A4", words("v", 20), "4"}, {"A5", "x", "5"}, blank}
	chunks, err := NewChunker(64, 0).ChunkTable(t.Context(), "table", domain.FormatTable(rows), nil)
	require.NoError(t, err)
	spans := make(map[string][]domain.TableRows)
	for _, chunk := range chunks {
		article, _, _ := strings.Cut(chunk.Text, " |")
		spans[article] = append(spans[article], *chunk.TableRows)
	}
	require.Equal(t, []domain.TableRows{{First: 1, Last: 4}}, spans["Article: A1"], "blank rows count, also in front")
	divided := spans["Article: A3"]
	require.Greater(t, len(divided), 1)
	for i, span := range divided {
		want := domain.TableRows{First: 5, Last: 5}
		if i == len(divided)-1 {
			want.Last = 7
		}
		require.Equal(t, want, span)
	}
	require.Equal(t, []domain.TableRows{{First: 8, Last: 10}}, spans["Article: A4"])
}

func TestChunkTableWithAnEmbeddingProfile(t *testing.T) {
	profile := chunkInputProfile(t, `{"provider":"openai","model":"embed","revision":"r1","max_bytes":70}`,
		embeddinginput.Target{Provider: "openai", Model: "embed"})
	table := append(priceList(5), []string{"A-9", words("long", 30), "9,50", "10"})
	texts := tableTexts(t, NewChunker(512, 0), table, profile)
	all := strings.Join(texts, "\n")
	for _, text := range texts {
		require.LessOrEqual(t, len(text), 70)
	}
	for _, row := range table[1:6] {
		for _, cell := range row {
			require.Contains(t, all, cell)
		}
	}
	require.Contains(t, all, "long29")
}

// A model that counts more tokens than the estimate gets smaller chunks, and no cell gets lost.
func TestChunkTableWithATokenProfile(t *testing.T) {
	const limit = 25
	profile := testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", limit)
	table := append(priceList(40), []string{"A-x", "49,1|99,2|" + strings.Repeat("7;8;", 60) + "end", "x", "10"})
	texts := tableTexts(t, NewChunker(512, 0), table, profile)
	for _, text := range texts {
		require.NoError(t, profile.Allows(t.Context(), text))
	}
	all := strings.Join(texts, "\n")
	for i := range 40 {
		require.Equal(t, 1, strings.Count(all, fmt.Sprintf("Net price: %d,50", i)), i)
		require.Contains(t, all, fmt.Sprintf("Article: A-%d", i))
	}
	require.Contains(t, all, "end")

	small := NewChunker(8, 0)
	require.Equal(t, tableTexts(t, small, table[:2], nil), tableTexts(t, small, table[:2], profile))
	plain, err := small.ChunkTable(t.Context(), "table", domain.FormatTable(table[:2]), nil)
	require.NoError(t, err)
	profiled, err := small.ChunkTable(t.Context(), "table", domain.FormatTable(table[:2]), profile)
	require.NoError(t, err)
	require.NotEqual(t, plain[0].ID, profiled[0].ID)
}

func TestChunkTableOfTooManyRows(t *testing.T) {
	profile := chunkInputProfile(t, `{"provider":"openai","model":"embed","revision":"r1","max_characters":7}`,
		embeddinginput.Target{Provider: "openai", Model: "embed"})
	for name, tt := range map[string]struct {
		size    int
		row     string
		profile *embeddinginput.Profile
	}{
		"estimated tokens": {8, "1 2 3 4", nil},
		"with a profile":   {512, "1234", profile},
	} {
		text := "a" + strings.Repeat("\n"+tt.row, maxTableChunks)
		chunks, err := NewChunker(tt.size, 0).ChunkTable(t.Context(), "table", text, tt.profile)
		require.NoError(t, err, name)
		require.Len(t, chunks, maxTableChunks, name)
		require.Equal(t, "a: "+tt.row, chunks[0].Text, name)
		_, err = NewChunker(tt.size, 0).ChunkTable(t.Context(), "table", text+"\n1", tt.profile)
		require.ErrorIs(t, err, errTableChunkCount, name)
		require.ErrorIs(t, err, domain.ErrPermanent, name)
	}
}

// Without a profile too, a chunk of many tokens stays below the bytes that a store takes.
func TestChunkTableOfTheLargestSize(t *testing.T) {
	table := [][]string{{"Article", "Text"}}
	for i := range 40 {
		table = append(table, []string{fmt.Sprintf("A-%d", i), strings.Repeat("abcdefgh", 250)})
	}
	require.Greater(t, len(tableTexts(t, NewChunker(8192, 0), table, nil)), 2)
}

// A long first cell says little about the row and would take the room of the others.
func TestChunkTableRepeatsOnlyAShortFirstCell(t *testing.T) {
	row := []string{words("f", 12)}
	names := []string{"First"}
	for i := range 20 {
		names, row = append(names, fmt.Sprintf("Field %d", i)), append(row, fmt.Sprintf("value-%d", i))
	}
	texts := tableTexts(t, NewChunker(40, 0), [][]string{names, row}, nil)
	require.Greater(t, len(texts), 2)
	require.Equal(t, 1, strings.Count(strings.Join(texts, "\n"), "First: "))
}

func TestChunkTableRefusesWhatItCannotRead(t *testing.T) {
	_, err := NewChunker(512, 0).ChunkTable(t.Context(), "table", "a\tb\n\"open", nil)
	require.Error(t, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewChunker(512, 0).ChunkTable(canceled, "table", domain.FormatTable(priceList(3)), nil)
	require.ErrorIs(t, err, context.Canceled)
}

func FuzzChunkTable(f *testing.F) {
	f.Add("a\tb\n1\t2", uint16(10))
	f.Add("a\n\"x|y\n z\"", uint16(2))
	f.Add("長長長長\tb\n值\t"+strings.Repeat("word ", 50)+"x", uint16(20))
	f.Fuzz(func(t *testing.T, text string, size uint16) {
		rows, err := domain.ParseTable(text)
		if err != nil || len(rows) < 2 || len(text) > 20_000 {
			t.Skip()
		}
		for _, row := range rows {
			if len(row) > len(rows[0]) {
				t.Skip()
			}
		}
		c := NewChunker(int(size%1000), int(size%7))
		for _, chunk := range tableTexts(t, c, rows, nil) {
			if strings.TrimSpace(chunk) == "" {
				t.Fatalf("a chunk of %q is blank", text)
			}
		}
	})
}
