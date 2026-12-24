package postgres

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// The position of a slide is the count of form feeds before it, so a stored
// presentation must return from the database with each of them.
func TestStoredTextKeepsSlideBorders(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	const text = "\n\n\fSecond slide \\f 界\n\n\f\n\n\fFourth\tslide\n\n\f"
	req := jobsRequest(text)
	kind := "pptx"
	req.Document.FileType = &kind
	req.Document.Metadata = map[string]any{"note": text}
	accepted, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)

	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, text, job.Document.Content)
	require.Equal(t, text, job.Document.Metadata["note"])
	stored, err := c.GetDocument(t.Context(), accepted.DocumentID)
	require.NoError(t, err)
	require.Equal(t, text, stored.Content)

	var encoded []byte
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT to_jsonb(content) FROM documents WHERE id=$1`, string(accepted.DocumentID)).Scan(&encoded))
	var decoded string
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, text, decoded)

	// A dump writes the rows in this format, and a restore reads them.
	conn, err := c.Pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	var dump bytes.Buffer
	_, err = conn.Conn().PgConn().CopyTo(t.Context(), &dump, `COPY (SELECT content FROM documents) TO STDOUT`)
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), `CREATE TEMP TABLE restored(content text)`)
	require.NoError(t, err)
	_, err = conn.Conn().PgConn().CopyFrom(t.Context(), &dump, `COPY restored FROM STDIN`)
	require.NoError(t, err)
	var restored string
	require.NoError(t, conn.QueryRow(t.Context(), `SELECT content FROM restored`).Scan(&restored))
	require.Equal(t, text, restored)
}
