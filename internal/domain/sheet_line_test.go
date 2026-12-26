package domain

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestMixSheetLineAddsThreeTenthsOfTheLine(t *testing.T) {
	chunk, line := []float32{0, 5}, []float32{2, 0}
	mixed, err := MixSheetLine(chunk, line)
	require.NoError(t, err)
	length := math.Sqrt(1 + 0.3*0.3)
	require.InDelta(t, 0.3/length, mixed[0], 1e-7)
	require.InDelta(t, 1/length, mixed[1], 1e-7)
	require.Equal(t, []float32{0, 5}, chunk)
	require.Equal(t, []float32{2, 0}, line)

	for _, bad := range [][]float32{nil, {1}, {0, 0}, {float32(math.NaN()), 1}, {float32(math.Inf(1)), 1}} {
		_, err = MixSheetLine(chunk, bad)
		require.ErrorIs(t, err, errNoSheetLineVector)
		_, err = MixSheetLine(bad, line)
		require.ErrorIs(t, err, errNoSheetLineVector)
	}
}

// A chunk without its line in the comparison still counts as a vector of the same model.
func TestTheLineKeepsAVectorCloseToItsChunk(t *testing.T) {
	lowest := 1.0
	for degree := range 181 {
		angle := float64(degree) * math.Pi / 180
		chunk := []float32{1, 0}
		mixed, err := MixSheetLine(chunk, []float32{float32(math.Cos(angle)), float32(math.Sin(angle))})
		require.NoError(t, err)
		similarity, ok := CosineSimilarity(chunk, mixed)
		require.True(t, ok)
		lowest = min(lowest, similarity)
	}
	require.Greater(t, lowest, 0.95)
	require.Greater(t, lowest, SameModelSimilarity)
}

func TestMixSheetLinesTakesTheChunkThatTheLineNames(t *testing.T) {
	chunks := []Chunk{
		{Index: 0, Embedding: []float32{1, 0}},
		{Index: 1, Embedding: []float32{0, 1}},
		{Index: 2, Embedding: []float32{1, 0}, SheetLine: &SheetLine{Text: "b", Chunk: 1}},
		{Index: 3, Embedding: []float32{0, 1}, SheetLine: &SheetLine{Text: "a", Chunk: 0}},
		{Index: 4, Embedding: []float32{7, 7}, SheetLine: &SheetLine{Text: "a", Chunk: 0}},
	}
	mixed := []bool{false, false, false, false, true}
	require.NoError(t, MixSheetLines(chunks, mixed))
	require.Equal(t, []bool{false, false, true, true, true}, mixed)
	want, err := MixSheetLine([]float32{1, 0}, []float32{0, 1})
	require.NoError(t, err)
	require.Equal(t, want, chunks[2].Embedding)
	require.Equal(t, []float32{want[1], want[0]}, chunks[3].Embedding)
	require.Equal(t, []float32{7, 7}, chunks[4].Embedding, "a stored vector is not mixed again")
	require.Equal(t, []float32{1, 0}, chunks[0].Embedding)

	require.Error(t, MixSheetLines([]Chunk{{Index: 1, Embedding: []float32{1}, SheetLine: &SheetLine{Text: "a"}}}, []bool{false}))
}

func TestTableHeadingIsBounded(t *testing.T) {
	heading := func(text string) string { return Chunk{SheetLine: &SheetLine{Text: text}}.TableHeading() }
	require.Empty(t, Chunk{}.TableHeading())
	require.Equal(t, "2023: Shops | in CHF", heading("2023: Shops | in CHF"))
	require.Equal(t, strings.Repeat("a", 1024), heading(strings.Repeat("a", 1024)))
	require.Equal(t, strings.TrimSpace(strings.Repeat("word ", 204))+"…", heading(strings.Repeat("word ", 300)))
	require.Equal(t, strings.Repeat("a", 1021)+"…", heading(strings.Repeat("a", 1021)+" more words"))
	require.Equal(t, "2023: "+strings.Repeat("店", 338)+"…", heading("2023: "+strings.Repeat("店", 400)), "an early space does not end it")
	long := heading(strings.Repeat("店", 400))
	require.True(t, utf8.ValidString(long))
	require.LessOrEqual(t, len(long), 1024)
}
