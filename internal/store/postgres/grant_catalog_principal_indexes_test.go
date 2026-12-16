package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// catalogReads returns the sequential scans and the rows that run reads from
// ownership and grants in tx; see rowsRead for why the difference of two
// readings inside one transaction counts run's reads alone.
func catalogReads(ctx context.Context, t *testing.T, tx pgx.Tx, run func()) (scans, rows int64) {
	t.Helper()
	read := func() (scans, rows int64) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT COALESCE(sum(seq_scan), 0), COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0)
FROM pg_stat_xact_user_tables
WHERE relid IN ('grant_catalog_document_ownership'::regclass, 'grant_catalog_document_grants'::regclass)`).Scan(&scans, &rows))
		return scans, rows
	}
	scansBefore, rowsBefore := read()
	run()
	scansAfter, rowsAfter := read()
	return scansAfter - scansBefore, rowsAfter - rowsBefore
}

// TestGrantCatalogPrincipalIndexes checks the definitions of the per-principal
// indexes and that the emptiness check of a principal who owns nothing reads
// that principal's rows, not every ownership row and grant of the tenant.
func TestGrantCatalogPrincipalIndexes(t *testing.T) {
	parallelDatabaseTest(t)
	ctx := t.Context()
	c := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, c.RunMigrations(ctx))

	rows, err := c.Pool.Query(ctx, `SELECT i.indexname, i.tablename, i.indexdef, x.indisunique
FROM pg_indexes i JOIN pg_class r ON r.relname = i.indexname JOIN pg_index x ON x.indexrelid = r.oid
WHERE i.indexname IN ('grant_catalog_document_ownership_principal', 'grant_catalog_document_grants_principal')
ORDER BY i.indexname`)
	require.NoError(t, err)
	type definition struct {
		Name, Table, Definition string
		Unique                  bool
	}
	definitions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[definition])
	require.NoError(t, err)
	require.Len(t, definitions, 2)
	require.Equal(t, "grant_catalog_document_grants", definitions[0].Table)
	require.Regexp(t, ` USING btree \(tenant_id, principal_id, document_id\) WHERE can_read$`, definitions[0].Definition)
	require.Equal(t, "grant_catalog_document_ownership", definitions[1].Table)
	require.Regexp(t, ` USING btree \(tenant_id, principal_id, document_id\)$`, definitions[1].Definition)
	require.False(t, definitions[0].Unique || definitions[1].Unique)

	tenant, owner, reader, stranger := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	grantees := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	principals := append([]string{owner, reader, stranger}, grantees...)
	require.NoError(t, pgx.BeginFunc(ctx, c.Pool, func(tx pgx.Tx) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO grant_catalog_tenants (tenant_id) VALUES ($1)`, []any{tenant}},
			{`INSERT INTO grant_catalog_collections (tenant_id, collection) VALUES ($1, '')`, []any{tenant}},
			{`INSERT INTO grant_catalog_principals (principal_id, tenant_id, issuer, subject, enabled)
SELECT p, $2::uuid, 'index-fixture', p::text, TRUE FROM unnest($1::text[]::uuid[]) p`, []any{principals, tenant}},
			{`CREATE TEMP TABLE index_input ON COMMIT DROP AS
SELECT i AS ordinal, md5('index document' || i)::uuid AS doc, md5('index incarnation' || i)::uuid AS incarnation
FROM generate_series(0, 4999) i`, nil},
			{`INSERT INTO documents (id, incarnation, content, status, chunk_count, doc_type, collection)
SELECT doc, incarnation, 'index fixture', 'completed', 1, 'guide', '' FROM index_input`, nil},
			{`INSERT INTO grant_catalog_assigned_incarnations (document_id, incarnation) SELECT doc, incarnation FROM index_input`, nil},
			{`INSERT INTO grant_catalog_document_ownership
(document_id, incarnation, tenant_id, principal_id, collection, source_version, ready)
SELECT i.doc, i.incarnation, $1::uuid, $2::uuid, '', s.source_version, TRUE
FROM index_input i JOIN grant_catalog_source_documents s ON s.document_id = i.doc AND s.incarnation = i.incarnation`,
				[]any{tenant, owner}},
			{`UPDATE documents SET grant_catalog_assigned = TRUE WHERE id IN (SELECT doc FROM index_input)`, nil},
			// 20,000 grants to other principals, and one to the reader.
			{`INSERT INTO grant_catalog_document_grants (tenant_id, document_id, incarnation, principal_id, can_read, can_download)
SELECT $1::uuid, i.doc, i.incarnation, g, TRUE, FALSE FROM index_input i CROSS JOIN unnest($2::text[]::uuid[]) g
UNION ALL
SELECT $1::uuid, doc, incarnation, $3::uuid, TRUE, FALSE FROM index_input WHERE ordinal = 4321`, []any{tenant, grantees, reader}},
		} {
			if _, execErr := tx.Exec(ctx, statement.sql, statement.args...); execErr != nil {
				return execErr
			}
		}
		return nil
	}))
	_, err = c.Pool.Exec(ctx, `ANALYZE documents, grant_catalog_principals, grant_catalog_document_ownership, grant_catalog_document_grants`)
	require.NoError(t, err)

	check := readScopeSQL("grant_catalog_readable_documents", "", false)
	emptiness := func(tx pgx.Tx, principal string) (found int, scans, read int64) {
		t.Helper()
		scans, read = catalogReads(ctx, t, tx, func() {
			rows, queryErr := tx.Query(ctx, check, tenant, principal, nil, "", "", 1)
			require.NoError(t, queryErr)
			for rows.Next() {
				found++
			}
			require.NoError(t, rows.Err())
		})
		return found, scans, read
	}
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for principal, want := range map[string]int{reader: 1, stranger: 0} {
		found, scans, read := emptiness(tx, principal)
		require.Equal(t, want, found)
		require.Zero(t, scans, "no sequential scan of ownership or grants")
		require.LessOrEqual(t, read, int64(10), "only the principal's own rows are read")
	}
	// Without the indexes the same check reads the tenant's rows, which shows
	// that the bound above comes from the indexes.
	_, err = tx.Exec(ctx, `DROP INDEX grant_catalog_document_ownership_principal, grant_catalog_document_grants_principal`)
	require.NoError(t, err)
	found, _, read := emptiness(tx, reader)
	require.Equal(t, 1, found)
	require.GreaterOrEqual(t, read, int64(5000))
}
