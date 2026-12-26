package postgres

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Another DATABASE_SCHEMA begins with an empty store, and the documents stay where they are.
func TestOtherStoresNamesTheSchemaWithTheDocuments(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	bound := func(schema string, opts ...Option) *Client {
		c, err := NewClientWithSchema(ctx, dsn, schema, opts...)
		require.NoError(t, err)
		t.Cleanup(c.Pool.Close)
		return c
	}
	look := func(c *Client) []string {
		stores, err := c.OtherStores(ctx)
		require.NoError(t, err)
		return stores
	}
	first := bound("")
	require.Empty(t, look(first), "the database is empty")
	require.NoError(t, first.RunMigrations(ctx))

	grantExec(t, first, `CREATE SCHEMA "New Store"`)
	grantExec(t, first, `CREATE SCHEMA other_program`)
	grantExec(t, first, `CREATE TABLE other_program.documents (id int)`)
	grantExec(t, first, `CREATE TABLE other_program.schema_migrations (version int)`)
	grantExec(t, first, `INSERT INTO other_program.documents VALUES (1)`)
	second := bound("New Store")
	require.Empty(t, look(second), "the other store has no document, and the other program is no store")

	grantExec(t, first, `INSERT INTO documents (content) VALUES ('text')`)
	require.Equal(t, []string{"public"}, look(second))
	require.Equal(t, -1, historyRows(t, second), "the look makes nothing")
	require.Empty(t, look(first), "the store in use is no other one")

	// A login without a right on the other schema gets no name and no error.
	role := pgtest.Role(t, dsn, "stranger")
	grantExec(t, first, `CREATE ROLE `+role)
	grantExec(t, first, `GRANT USAGE ON SCHEMA "New Store" TO `+role)
	stranger := bound("New Store", func(cfg *pgxpool.Config) { cfg.ConnConfig.RuntimeParams["role"] = role })
	require.Empty(t, look(stranger), "no right on the table")
	grantExec(t, first, `GRANT SELECT (id) ON documents TO `+role)
	require.Equal(t, []string{"public"}, look(stranger), "a right on one column is enough")

	// The owner of the other table can attach code to it, which must not run for this login.
	grantExec(t, first, `CREATE SEQUENCE policy_runs`)
	grantExec(t, first, `GRANT USAGE ON SEQUENCE policy_runs TO `+role)
	grantExec(t, first, `CREATE POLICY counted ON documents USING (nextval('public.policy_runs') > 0)`)
	grantExec(t, first, `ALTER TABLE documents ENABLE ROW LEVEL SECURITY`)
	require.Equal(t, []string{"public"}, look(stranger))
	var ran bool
	require.NoError(t, first.Pool.QueryRow(ctx, `SELECT is_called FROM policy_runs`).Scan(&ran))
	require.False(t, ran, "the look reads the other table")
	grantExec(t, first, `REVOKE USAGE ON SCHEMA public FROM PUBLIC`)
	require.Empty(t, look(stranger), "no right on the schema")

	require.NoError(t, second.RunMigrations(ctx))
	require.Empty(t, look(second), "the store is there now")
}

// migratedStore records the order of the steps of MigrateCorpus.
type migratedStore struct {
	others []string
	err    error
	steps  []string
}

func (s *migratedStore) OtherStores(context.Context) ([]string, error) {
	s.steps = append(s.steps, "look")
	return s.others, s.err
}

func (s *migratedStore) RunMigrations(context.Context) error {
	s.steps = append(s.steps, "migrate")
	return nil
}

func (s *migratedStore) CheckMetadataCorpus(context.Context) error {
	s.steps = append(s.steps, "check")
	return nil
}

func TestMigrateCorpusWarnsBeforeItMakesASecondStore(t *testing.T) {
	for name, tc := range map[string]struct {
		others []string
		err    error
		warned bool
	}{
		"another store":     {[]string{"public", "archive"}, nil, true},
		"no other store":    {nil, nil, false},
		"no right to look":  {nil, errors.New("permission denied for schema secret"), false},
		"names and a fault": {[]string{"public"}, errors.New("connection closed"), false},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&log, nil)))
			store := &migratedStore{others: tc.others, err: tc.err}
			require.NoError(t, MigrateCorpus(t.Context(), store), "the look never stops the migrations")
			require.Equal(t, []string{"look", "migrate", "check"}, store.steps)
			if !tc.warned {
				require.Empty(t, log.String())
				return
			}
			require.Contains(t, log.String(), `"level":"WARN"`)
			require.Contains(t, log.String(), "DATABASE_SCHEMA")
			require.Contains(t, log.String(), `"schemas_with_documents":["public","archive"]`)
		})
	}
}
