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
	table := domain.ScoredChunk{Chunk: domain.Chunk{ID: "a", DocumentID: "a", Text: "Article: A17", TableRows: &domain.TableRows{First: 41, Last: 80, Total: 300}}}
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
	}
}
