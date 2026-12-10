package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
)

func TestGrantCatalogRejectsIncompatibleFlagsBeforeConnecting(t *testing.T) {
	for _, args := range [][]string{
		{"-migrate", "-activate-grants"},
		{"-migrate", "-dry-run"},
		{"-activate-grants", "-vector-dimensions", "256"},
		{"extra-arg"},
	} {
		err := run(t.Context(), args, "invalid connection string", "", strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "-activate-grants")
	}
}

func TestGrantCatalogActivateGrantsCommand(t *testing.T) {
	databaseURL := pgtest.Start(t)
	c, err := postgres.NewClient(t.Context(), databaseURL)
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)
	require.NoError(t, c.RunMigrations(t.Context()))

	var dryOut bytes.Buffer
	require.ErrorContains(t, run(t.Context(), []string{"-activate-grants", "-dry-run"}, databaseURL, "", strings.NewReader(""), &dryOut),
		"checkpointed document deletion must be activated first")
	require.Empty(t, dryOut.String())
	_, err = c.ActivateDeletion(t.Context())
	require.NoError(t, err)
	require.NoError(t, run(t.Context(), []string{"-activate-grants", "-dry-run"}, databaseURL, "", strings.NewReader(""), &dryOut))
	var dryRes postgres.GrantsActivationResult
	require.NoError(t, json.Unmarshal(dryOut.Bytes(), &dryRes))
	require.True(t, dryRes.DryRun)
	require.False(t, dryRes.AlreadyActive)

	var out bytes.Buffer
	require.NoError(t, run(t.Context(), []string{"-activate-grants"}, databaseURL, "", strings.NewReader(""), &out))
	var res postgres.GrantsActivationResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &res))
	require.Equal(t, "grants", res.AuthzMode)
	require.False(t, res.DryRun)
	require.False(t, res.AlreadyActive)
	require.EqualValues(t, 1, res.Revision)
}

func TestGrantCatalogRejectsDuplicateInputBeforeConnecting(t *testing.T) {
	for _, raw := range []string{
		`{"expected_revision":1,"expected_revision":0}`,
		`{"batch_id":"10000000-0000-4000-8000-000000000001","expected_revision":0,"tenants":[{"tenant_id":null,"tenant_id":"10000000-0000-4000-8000-000000000002"}]}`,
	} {
		err := run(t.Context(), nil, "invalid connection string", "", strings.NewReader(raw), io.Discard)
		require.ErrorContains(t, err, "invalid grant batch JSON")
	}
}

func TestGrantCatalogInvalidDimensionsLeaveSchemaUntouched(t *testing.T) {
	databaseURL := pgtest.Start(t)
	c, err := postgres.NewClient(t.Context(), databaseURL)
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)
	for _, dimension := range []string{"-1", "0", "2001"} {
		t.Run(dimension, func(t *testing.T) {
			runErr := run(t.Context(), []string{"-migrate", "-vector-dimensions", dimension}, databaseURL, "", strings.NewReader(""), io.Discard)
			require.ErrorContains(t, runErr, "vector dimensions must be between 1 and 2000")
			var untouched bool
			require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT to_regclass('public.schema_migrations') IS NULL
				AND to_regclass('public.documents') IS NULL AND NOT EXISTS (SELECT FROM pg_extension WHERE extname='vector')`).Scan(&untouched))
			require.True(t, untouched)
		})
	}
}

func TestGrantCatalogUsesDatabaseSchema(t *testing.T) {
	ctx := t.Context()
	databaseURL := pgtest.Start(t)
	c, err := postgres.NewClient(ctx, databaseURL)
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)
	_, err = c.Pool.Exec(ctx, `CREATE SCHEMA "Catalog Corpus"`)
	require.NoError(t, err)

	err = run(ctx, []string{"-activate-grants", "-dry-run"}, databaseURL, "Catalog Corpus", strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, postgres.ErrMetadataSchema, "an unmigrated schema is refused before any work")
	require.NotContains(t, err.Error(), "Catalog Corpus")

	require.NoError(t, run(ctx, []string{"-migrate"}, databaseURL, "Catalog Corpus", strings.NewReader(""), io.Discard))
	var named, resolved bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT to_regclass('"Catalog Corpus".schema_migrations') IS NOT NULL,
		to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&named, &resolved))
	require.True(t, named, "migrations must land in the configured schema")
	require.False(t, resolved, "the default schema must stay untouched")

	err = run(ctx, []string{"-activate-grants", "-dry-run"}, databaseURL, "Catalog Corpus", strings.NewReader(""), io.Discard)
	require.ErrorContains(t, err, "checkpointed document deletion must be activated first", "the command runs once the corpus is migrated")
	require.NotErrorIs(t, err, postgres.ErrMetadataSchema)
}

func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	return port
}

func isolatePostgresEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"PGPASSWORD", "PGPASSFILE", "PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLROOTCERT",
		"PGSSLCERT", "PGSSLKEY", "PGHOST", "PGPORT", "PGUSER", "PGDATABASE",
	} {
		t.Setenv(name, "")
	}
}

func TestGrantCatalogReportsConnectFailureClass(t *testing.T) {
	const (
		user     = "catalog-user-canary"
		password = "catalog-password-canary"
		database = "catalog-database-canary"
		schema   = "Secret Catalog Schema"
	)
	port := closedLoopbackPort(t)
	refusedDSN := "postgres://" + user + ":" + password + "@127.0.0.1:" + port + "/" + database + "?sslmode=disable&connect_timeout=2"
	invalidDSN := "postgres://" + user + ":" + password + "@127.0.0.1:" + port + "/" + database + "?sslmode=invalid"

	for _, tc := range []struct {
		name, schema string
	}{
		{name: "unset", schema: ""},
		{name: "set", schema: schema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatePostgresEnv(t)
			err := run(t.Context(), []string{"-activate-grants", "-dry-run"}, refusedDSN, tc.schema, strings.NewReader(""), io.Discard)
			require.EqualError(t, err, "postgres: ping: connection refused")
			require.ErrorIs(t, err, postgres.ErrConnect)
			require.NotErrorIs(t, err, postgres.ErrMetadataSchema)
			for _, rendered := range []string{err.Error(), fmt.Sprintf("%+v", err)} {
				for _, canary := range []string{user, password, database, schema, "Secret", "127.0.0.1", port} {
					require.NotContains(t, rendered, canary)
				}
			}

			cfgErr := run(t.Context(), []string{"-activate-grants", "-dry-run"}, invalidDSN, tc.schema, strings.NewReader(""), io.Discard)
			require.EqualError(t, cfgErr, "cannot connect to the metadata database")
			require.NotErrorIs(t, cfgErr, postgres.ErrConnect)
			require.NotErrorIs(t, cfgErr, postgres.ErrMetadataSchema)
			require.NotErrorIs(t, cfgErr, postgres.ErrInvalidConfig)
		})
	}

	isolatePostgresEnv(t)
	invalidSchemaErr := run(t.Context(), []string{"-activate-grants", "-dry-run"}, refusedDSN, "pg_reserved", strings.NewReader(""), io.Discard)
	require.EqualError(t, invalidSchemaErr, "cannot connect to the metadata database")
	require.NotErrorIs(t, invalidSchemaErr, postgres.ErrConnect)
	require.NotErrorIs(t, invalidSchemaErr, postgres.ErrMetadataSchema)
}
