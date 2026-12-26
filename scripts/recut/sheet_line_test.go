package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// textVector is another vector for every text.
func textVector(_ context.Context, text string) ([]float32, error) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(text))
	sum := h.Sum64()
	return []float32{float32(sum%997) + 1, float32(sum>>20%997) + 1, float32(sum>>40%997) + 1}, nil
}

// yearBook has the same shops in two sheets.
func yearBook(title string) string {
	rows := [][]string{{"Town", "Staff"}}
	for i := range 30 {
		rows = append(rows, []string{fmt.Sprintf("Town %d", i), fmt.Sprint(i)})
	}
	return domain.FormatSheets([]domain.SheetTable{
		{Name: "Info", Titles: []string{"About this file"}},
		{Name: "2023", Titles: []string{title}, Rows: rows}, {Name: "2024", Titles: []string{title}, Rows: rows},
	})
}

// uploaded returns the chunks that an upload stores for a workbook.
func uploaded(t *testing.T, text string, size int, withoutLines bool) []domain.Chunk {
	t.Helper()
	ic := pipeline.NewIngestContext(domain.DocumentID(documentID(1)), text, nil)
	ic.FileType, ic.WithoutSheetLines = new("xlsx"), withoutLines
	require.NoError(t, cutter(size).Run(t.Context(), ic))
	require.NoError(t, pipeline.NewEmbedStage(embedderFunc(textVector), 1).Run(t.Context(), ic))
	return ic.Chunks
}

func bookCorpus(text string, chunks []domain.Chunk) (*fakeCorpus, *pgstore.StoredDocument) {
	c := newCorpus("replaced")
	doc := c.docs[documentID(1)]
	doc.Text, doc.FileType, doc.Chunks, doc.Outdated = text, new("xlsx"), chunks, true
	return c, doc
}

// newSheetRecutter runs with a comparison of the model, as the command does.
func newSheetRecutter(c corpus, size int, opts options, sent *[]string) *recutter {
	r := newRecutter(c, size, opts, func(ctx context.Context, text string) ([]float32, error) {
		*sent = append(*sent, text)
		return textVector(ctx, text)
	})
	r.compareModel = true
	if r.meter != nil {
		r.embed = pipeline.NewEmbedStage(r.meter, 1) // One request at a time writes to sent.
	}
	return r
}

func TestStoredWorkbooksGetTheirLinesWithoutARequest(t *testing.T) {
	text := yearBook("Shops")
	c, doc := bookCorpus(text, uploaded(t, text, 40, true))
	var sent []string
	preview := newSheetRecutter(c, 40, options{MaxDocuments: 1000, Outdated: true}, &sent)
	require.NoError(t, preview.run(t.Context()))
	require.Equal(t, 1, preview.report.Cut)
	require.Zero(t, preview.report.EmbeddingCalls)
	require.Zero(t, preview.report.EstimatedTokens)

	opts := applied(0)
	opts.Outdated = true
	r := newSheetRecutter(c, 40, opts, &sent)
	require.NoError(t, r.run(t.Context()))
	require.Empty(t, sent)
	require.True(t, r.report.Complete)
	require.Equal(t, uploaded(t, text, 40, false), doc.Chunks, "a recut store equals a new upload")

	opts.Outdated = false
	again := newSheetRecutter(c, 40, opts, &sent)
	require.NoError(t, again.run(t.Context()))
	require.Equal(t, 1, again.report.Equal)
	require.Len(t, c.exchanged, 1)
}

func TestAMixedVectorServesOnlyItsOwnLine(t *testing.T) {
	long := strings.Repeat("turnover of all shops ", 12)
	for name, tc := range map[string]struct {
		before, after         string
		sizeBefore, sizeAfter int
		reused                bool // Some rows keep their text and their line.
	}{
		"another chunk size":                 {yearBook("Shops"), yearBook("Shops"), 40, 80, false},
		"another title":                      {yearBook("Shops"), yearBook("Branches"), 40, 40, false},
		"another start of a long title":      {yearBook(long), yearBook(long), 64, 128, false},
		"another chunk with the same start":  {yearBook(long + "north"), yearBook(long + "south"), 256, 256, false},
		"a longer table in front of a sheet": {yearBook("Shops"), "\"\fNew: x\"\n" + yearBook("Shops"), 40, 40, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, doc := bookCorpus(tc.after, uploaded(t, tc.before, tc.sizeBefore, false))
			var sent []string
			r := newSheetRecutter(c, tc.sizeAfter, applied(1000), &sent)
			require.NoError(t, r.run(t.Context()))
			require.Equal(t, []string{documentID(1)}, c.exchanged)
			require.Equal(t, uploaded(t, tc.after, tc.sizeAfter, false), doc.Chunks)
			rows := 0
			for _, text := range sent[1:] { // The first request compares the model.
				if strings.HasPrefix(text, "Town: ") {
					rows++
				}
			}
			lined := 0
			for _, chunk := range doc.Chunks {
				if chunk.SheetLine != nil {
					lined++
				}
			}
			require.Equal(t, tc.reused, rows < lined, "%d of %d chunks with rows were embedded", rows, lined)
		})
	}
}

// A vector that the index lost is made again, and the others are not mixed twice.
func TestALostVectorOfAWorkbookIsMadeAgain(t *testing.T) {
	text := yearBook("Shops")
	for _, withoutLines := range []bool{true, false} {
		for _, lost := range []string{"2023: Shops", "Town: Town 0"} {
			before := uploaded(t, text, 40, withoutLines)
			c, doc := bookCorpus(text, before)
			for _, chunk := range before {
				if strings.HasPrefix(chunk.Text, lost) {
					c.lost = chunk.Text
				}
			}
			require.NotEmpty(t, c.lost)
			doc.Chunks = append([]domain.Chunk(nil), before...)
			doc.Chunks[len(before)-1].TokenCount++ // So the cut differs also with lines.
			var sent []string
			require.NoError(t, newSheetRecutter(c, 40, applied(1000), &sent).run(t.Context()))
			require.Equal(t, uploaded(t, text, 40, false), doc.Chunks, "%v, %s", withoutLines, lost)
		}
	}
}

func TestAWorkbookKeepsItsChunksWithoutTheRightOnLines(t *testing.T) {
	text := yearBook("Shops")
	before := uploaded(t, text, 40, true)
	c, doc := bookCorpus(text, before)
	doc.SheetLinesDenied = true
	var sent []string
	r := newSheetRecutter(c, 80, applied(1000), &sent)
	require.NoError(t, r.run(t.Context()))
	require.Empty(t, sent, "nothing is paid")
	require.Empty(t, c.exchanged)
	require.Equal(t, before, doc.Chunks)
	require.Equal(t, []failedDocument{{ID: documentID(1), Reason: sheetLinesDenied}}, r.report.Failed)
}
