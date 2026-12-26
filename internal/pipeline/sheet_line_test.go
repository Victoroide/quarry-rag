package pipeline

import (
	"context"
	"errors"
	"hash/fnv"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// textEmbedder gives every text a vector of its own and refuses one text as often as told.
type textEmbedder struct {
	texts   []string
	refused string
	times   int
}

func textVector(text string) []float32 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(text))
	sum := h.Sum64()
	return []float32{float32(sum%997) + 1, float32(sum>>20%997) + 1, float32(sum>>40%997) + 1}
}

func (e *textEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	e.texts = append(e.texts, text)
	if text == e.refused && e.times > 0 {
		e.times--
		return nil, errors.New("no answer")
	}
	return textVector(text), nil
}

func workbook(t *testing.T, name string) *IngestContext {
	t.Helper()
	text := domain.FormatSheets([]domain.SheetTable{
		{Name: "Info", Titles: []string{"About"}},
		{Name: "2023", Titles: []string{"Shops"}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
		{Name: "2024", Titles: []string{"Shops"}, Rows: [][]string{{"Town", "Staff"}, {"Aach", "7"}}},
	})
	ic := NewIngestContext("doc", text, nil)
	ic.FileType, ic.Incarnation = new("xlsx"), "a"
	require.NoError(t, NewChunkStage(chunker.NewChunker(512, 64)).Run(t.Context(), ic))
	require.Len(t, ic.Chunks, 5)
	ic.EmbeddedName = name
	return ic
}

func requireMixed(t *testing.T, ic *IngestContext) {
	t.Helper()
	for _, chunk := range ic.Chunks {
		want := textVector(domain.EmbeddingInput(ic.EmbeddedName, chunk.Text))
		if chunk.SheetLine != nil {
			var err error
			want, err = domain.MixSheetLine(want, textVector(domain.EmbeddingInput(ic.EmbeddedName, ic.Chunks[chunk.SheetLine.Chunk].Text)))
			require.NoError(t, err)
		}
		require.Equal(t, want, chunk.Embedding, "chunk %d", chunk.Index)
	}
}

func TestEmbedStageMixesTheLineWithoutARequest(t *testing.T) {
	for _, name := range []string{"", "book 7"} {
		ic, sent := workbook(t, name), &textEmbedder{}
		require.NoError(t, NewEmbedStage(sent, 1).Run(t.Context(), ic))
		require.Len(t, sent.texts, 5)
		requireMixed(t, ic)
		require.Equal(t, ic.Chunks[2].Text, ic.Chunks[4].Text)
		require.NotEqual(t, ic.Chunks[2].Embedding, ic.Chunks[4].Embedding, "equal rows of two sheets have two vectors")
	}
}

func TestAnotherAttemptDoesNotMixTwice(t *testing.T) {
	sent := &textEmbedder{}
	s := NewEmbedStage(sent, 1)
	first := workbook(t, "")
	require.NoError(t, s.Run(t.Context(), first))
	require.Positive(t, s.Keep(first)) // The vectors were made, but not stored.

	sent.texts = nil
	second := workbook(t, "")
	require.NoError(t, s.Run(t.Context(), second))
	require.Empty(t, sent.texts)
	requireMixed(t, second)
}

func TestAnAttemptThatEndedEarlyKeepsPlainVectors(t *testing.T) {
	for i, text := range []string{"Info: About", "2023: Shops", "2024: Shops"} {
		sent := &textEmbedder{refused: text, times: 1}
		s := NewEmbedStage(sent, 1)
		first := workbook(t, "")
		require.Error(t, s.Run(t.Context(), first))
		s.Keep(first)

		sent.texts = nil
		second := workbook(t, "")
		require.NoError(t, s.Run(t.Context(), second), "attempt %d", i)
		require.Contains(t, sent.texts, text)
		require.Less(t, len(sent.texts), 5+1)
		requireMixed(t, second)
	}
}

func TestWithoutTheRightToStoreLinesNothingIsMixed(t *testing.T) {
	ic, sent := workbook(t, ""), &textEmbedder{}
	ic.WithoutSheetLines = true
	require.NoError(t, NewChunkStage(chunker.NewChunker(512, 64)).Run(t.Context(), ic))
	require.NoError(t, NewEmbedStage(sent, 1).Run(t.Context(), ic))
	for _, chunk := range ic.Chunks {
		require.Nil(t, chunk.SheetLine)
		require.Equal(t, textVector(chunk.Text), chunk.Embedding)
	}
}

func TestThePromptDoesNotNameTheSheet(t *testing.T) {
	chunk := domain.ScoredChunk{Chunk: domain.Chunk{Text: "Town: Aach | Staff: 7", TableRows: &domain.TableRows{First: 1, Last: 1, Total: 9}}}
	system, parts := buildSynthesisPrompt("How many?", []domain.ScoredChunk{chunk}, []bool{false}, "b")
	chunk.Chunk.SheetLine = &domain.SheetLine{Text: "2023: Shops"}
	withLine, linedParts := buildSynthesisPrompt("How many?", []domain.ScoredChunk{chunk}, []bool{false}, "b")
	require.Equal(t, system, withLine)
	require.Equal(t, parts, linedParts)
}
