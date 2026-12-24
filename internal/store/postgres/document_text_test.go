package postgres

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestReadDocumentTextOnlyOfCompletedDocuments(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	documents := map[string]string{"completed": numberedID(1), "processing": numberedID(2), "failed": numberedID(3), "deleting": numberedID(4)}
	for status, id := range documents {
		storeSearched(t, c, searchedDocument{id: id, status: status, metadata: `{}`})
	}
	read := func(id string) (domain.DocumentText, bool) {
		t.Helper()
		text, found, err := c.ReadDocumentText(t.Context(), domain.DocumentID(id))
		require.NoError(t, err)
		return text, found
	}
	for status, id := range documents {
		text, found := read(id)
		require.Equal(t, status == "completed", found, status)
		if !found {
			require.Empty(t, text)
			continue
		}
		var incarnation string
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT incarnation::text FROM documents WHERE id=$1::uuid`, id).Scan(&incarnation))
		require.Equal(t, domain.DocumentText{Content: "Synthetic body", Incarnation: incarnation}, text)
	}
	_, found := read(numberedID(5))
	require.False(t, found)

	grantExec(t, c, `UPDATE documents SET content=E'\r\nπ\t' WHERE id=$1::uuid`, documents["completed"])
	text, found := read(documents["completed"])
	require.True(t, found)
	require.Equal(t, "\r\nπ\t", text.Content)
}
