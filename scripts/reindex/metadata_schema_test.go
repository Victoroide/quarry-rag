package main

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
)

func TestReindexRefusesUnboundMetadataSchema(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.Start(t)
	admin, err := pgstore.NewClient(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Pool.Close)
	_, err = admin.Pool.Exec(ctx, `CREATE SCHEMA "Reindex Corpus"`)
	require.NoError(t, err)
	cfg := &config.Config{DatabaseURL: dsn, DatabaseSchema: "Reindex Corpus"}

	_, err = connectMetadata(ctx, cfg)
	require.ErrorIs(t, err, pgstore.ErrMetadataSchema, "the tool never migrates, so an unmigrated schema is refused")
	cfg.DatabaseSchema = "Absent Corpus"
	_, err = connectMetadata(ctx, cfg)
	require.ErrorIs(t, err, pgstore.ErrMetadataSchema)

	owner, err := pgstore.NewClientWithSchema(ctx, dsn, "Reindex Corpus")
	require.NoError(t, err)
	t.Cleanup(owner.Pool.Close)
	require.NoError(t, owner.RunMigrations(ctx))
	cfg.DatabaseSchema = "Reindex Corpus"
	pg, err := connectMetadata(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pg.Pool.Close)
	require.NoError(t, requireMigration(ctx, pg))

	cfg.DatabaseSchema = ""
	unbound, err := connectMetadata(ctx, cfg)
	require.NoError(t, err, "without the setting the tool resolves the schema through the search path")
	t.Cleanup(unbound.Pool.Close)
}
