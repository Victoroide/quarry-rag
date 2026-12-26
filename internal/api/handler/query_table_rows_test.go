package handler

import (
	"encoding/json"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

// The answer, the evidence mode and the stream build their chunks in one place.
func TestScoredChunksNameTheirTableRows(t *testing.T) {
	table := domain.ScoredChunk{Chunk: domain.Chunk{ID: "a", DocumentID: "a", Text: "Article: A17", TableRows: &domain.TableRows{First: 41, Last: 80, Total: 300}, SheetLine: &domain.SheetLine{Text: "2023: Shops"}}}
	other := domain.ScoredChunk{Chunk: domain.Chunk{ID: "b", DocumentID: "b", Text: "text"}}
	hits := []domain.ScoredChunk{table, other}
	for _, mode := range []domain.AnswerMode{domain.AnswerModeGenerated, domain.AnswerModeEvidence} {
		qc := &pipeline.QueryContext{AnswerMode: mode, RetrievedChunks: hits, Excerpts: hits, Truncated: []bool{true, false}}
		body, err := json.Marshal(queryScoredChunks(qc))
		require.NoError(t, err)
		var chunks []map[string]any
		require.NoError(t, json.Unmarshal(body, &chunks))
		require.Len(t, chunks, 2)
		require.Equal(t, map[string]any{"first": 41.0, "last": 80.0, "total": 300.0}, chunks[0]["table_rows"], mode)
		require.NotContains(t, chunks[1], "table_rows", mode)
		require.Equal(t, "2023: Shops", chunks[0]["table_heading"], mode)
		require.NotContains(t, chunks[1], "table_heading", mode)
	}
}

func TestCitationsNameTheHeadingOfTheirTable(t *testing.T) {
	hits := []domain.ScoredChunk{
		{Chunk: domain.Chunk{DocumentID: "a", Text: "Town: Aach | Staff: 7", SheetLine: &domain.SheetLine{Text: "2023: Shops"}}},
		{Chunk: domain.Chunk{DocumentID: "b", Text: "Bern has nine."}},
	}
	_, citations := pipeline.VerifyCitations("Aach has 7 staff [1]. Bern has nine [2].", hits)
	body, err := json.Marshal(citationResponses(citations))
	require.NoError(t, err)
	var got []map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	require.Len(t, got, 2)
	require.Equal(t, "2023: Shops", got[0]["table_heading"])
	require.NotContains(t, got[1], "table_heading")
}
