package postgres

import (
	"context"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// historyRows counts the rows of the migration history, or -1 without the table.
func historyRows(t *testing.T, c *Client) int {
	t.Helper()
	var exists bool
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT to_regclass(format('%I.schema_migrations', current_schema())) IS NOT NULL`).Scan(&exists))
	if !exists {
		return -1
	}
	var rows int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM schema_migrations`).Scan(&rows))
	return rows
}

// The questions of `server check` read what is there and leave the database as it was.
func TestSchemaVersionsReadsAnOlderDatabaseWithoutChangingIt(t *testing.T) {
	c, err := NewClient(t.Context(), startTestDatabase(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })

	applied, known, err := c.SchemaVersions(t.Context())
	require.NoError(t, err)
	require.Zero(t, applied)
	require.Positive(t, known)
	require.Equal(t, -1, historyRows(t, c), "a database without a history gets none")

	require.NoError(t, c.RunMigrations(t.Context()))
	applied, known, err = c.SchemaVersions(t.Context())
	require.NoError(t, err)
	require.Equal(t, known, applied)

	// A database that an older release migrated misses the newest migration.
	_, err = c.Pool.Exec(t.Context(), `DELETE FROM schema_migrations WHERE version = $1`, known)
	require.NoError(t, err)
	rows := historyRows(t, c)
	applied, newest, err := c.SchemaVersions(t.Context())
	require.NoError(t, err)
	require.Equal(t, known, newest)
	require.Less(t, applied, known)
	require.Equal(t, rows, historyRows(t, c), "the missing migration is not applied")
	again, _, err := c.SchemaVersions(t.Context())
	require.NoError(t, err)
	require.Equal(t, applied, again)
}

func TestCountFailedDocumentsCountsOnlyTheFailedOnes(t *testing.T) {
	c := jobsDatabase(t)
	failed, err := c.CountFailedDocuments(t.Context())
	require.NoError(t, err)
	require.Zero(t, failed)
	var second domain.DocumentID
	for _, content := range []string{"first", "second", "third"} {
		id := jobsAccept(t, c, content)
		if content == "second" {
			second = id
		}
	}
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET status = 'failed' WHERE id = $1`, string(second))
	require.NoError(t, err)
	failed, err = c.CountFailedDocuments(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, failed)
	queue, err := c.IngestJobQueue(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 3, queue.Pending, "counting the failed documents leaves the jobs as they are")
}

func TestVectorTableExistsCreatesNothing(t *testing.T) {
	c := jobsDatabase(t)
	exists, err := c.VectorTableExists(t.Context(), domain.LegacyGeneration)
	require.NoError(t, err)
	require.False(t, exists)
	exists, err = c.VectorTableExists(t.Context(), "second")
	require.NoError(t, err)
	require.False(t, exists)
	var created bool
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT to_regclass('chunk_vectors') IS NOT NULL OR to_regclass('chunk_vectors_second') IS NOT NULL`).Scan(&created))
	require.False(t, created, "asking for a table does not make it")

	_, err = c.Pool.Exec(t.Context(), `CREATE TABLE chunk_vectors_second (id int)`)
	require.NoError(t, err)
	exists, err = c.VectorTableExists(t.Context(), "second")
	require.NoError(t, err)
	require.True(t, exists)
	_, err = c.VectorTableExists(t.Context(), "Not A Name")
	require.Error(t, err)
}

func TestServedIndexReadsWhatTheServerBinds(t *testing.T) {
	c := jobsDatabase(t)
	configured := domain.EmbeddingProfile{Provider: "openai", Model: "m", Dimensions: 4, Metric: "cosine"}
	for range 2 {
		served, err := c.ServedIndex(t.Context(), domain.LegacyGeneration, "postgres", "chunk_vectors", configured)
		require.NoError(t, err)
		require.Equal(t, domain.LegacyGeneration, served)
	}
	state, err := c.VectorState(t.Context())
	require.NoError(t, err)
	require.Empty(t, state.LegacyStore, "asking for the index does not bind it")
	require.NoError(t, c.PinVectorGeneration(t.Context(), domain.LegacyGeneration, "postgres", "chunk_vectors", "", configured))
	_, err = c.ServedIndex(t.Context(), domain.LegacyGeneration, "pinecone", "index", configured)
	require.ErrorIs(t, err, ErrGenerationDrift)
	_, err = c.ServedIndex(t.Context(), "second", "postgres", "chunk_vectors_second", configured)
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
}
