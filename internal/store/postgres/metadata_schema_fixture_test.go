package postgres

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// metadataWriterGrants are the documented reindex grants plus the writer
// operation grants for the login named {writer}.
const metadataWriterGrants = `
	GRANT SELECT ON documents, chunks, document_deletions, ingest_jobs,
		evaluation_fixtures, document_pdf_extractions, hosted_vector_revisions TO {writer};
	GRANT SELECT, INSERT, UPDATE ON vector_generations TO {writer};
	GRANT SELECT, INSERT, UPDATE, DELETE ON vector_generation_documents TO {writer};
	GRANT SELECT, UPDATE ON vector_state TO {writer};
	GRANT EXECUTE ON FUNCTION grant_catalog_document_tenant(uuid, uuid),
		hosted_manifest_cutover_counts(), vector_writer_state(), document_deletion_reserved(uuid),
		vector_writer_operation_begin(uuid,uuid,text,text,text,text,integer,timestamptz),
		vector_writer_operation_mark(uuid,uuid), vector_writer_operation_finish(uuid,uuid),
		vector_writer_operation_attempt(uuid,uuid,integer,text,text),
		vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text),
		vector_writer_operation_release(uuid,uuid,boolean),
		vector_writer_operation_drain_status() TO {writer}`

// Counterfeit metadata objects placed in the writer login's own schema, which
// leads the default search path through "$user".
const (
	counterfeitState = `CREATE TABLE {writer}.vector_state (singleton boolean PRIMARY KEY DEFAULT TRUE,
			active_generation text NOT NULL DEFAULT 'legacy', active_profile_hash text,
			frozen boolean NOT NULL DEFAULT FALSE, frozen_at timestamptz, freeze_generation text,
			legacy_store text, legacy_target text, legacy_host text, active_cleanup_ids text[],
			active_cleanup_reservation uuid, active_cleanup_sender uuid,
			writer_operations_enabled boolean NOT NULL DEFAULT FALSE);
		INSERT INTO {writer}.vector_state(singleton) VALUES (TRUE);
		GRANT SELECT, UPDATE ON {writer}.vector_state TO {writer}`
	counterfeitGate = `CREATE FUNCTION {writer}.vector_writer_state() RETURNS TABLE(active text, frozen boolean,
			profile_hash text, store text, target text, host text)
		LANGUAGE sql AS $$ SELECT 'legacy'::text, FALSE, ''::text, ''::text, ''::text, ''::text $$`
	counterfeitJournal  = `CREATE TABLE {writer}.vector_writer_operations (operation_id uuid)`
	counterfeitAttempts = `CREATE TABLE {writer}.vector_writer_operation_attempts (operation_id uuid);
		CREATE FUNCTION {writer}.vector_writer_operation_attempt(uuid,uuid,integer,text,text) RETURNS boolean LANGUAGE sql AS $$ SELECT TRUE $$;
		CREATE FUNCTION {writer}.vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text) RETURNS boolean LANGUAGE sql AS $$ SELECT TRUE $$;
		CREATE FUNCTION {writer}.vector_writer_operation_release(uuid,uuid,boolean) RETURNS boolean LANGUAGE sql AS $$ SELECT TRUE $$`
	counterfeitDocuments = `CREATE VIEW {writer}.documents AS SELECT '` + counterfeitDocumentID + `'::text AS id,
			'counterfeit content'::text AS content, '{}'::jsonb AS metadata, 0 AS chunk_count,
			NULL::text AS s3_key, NULL::text AS incarnation, 'completed'::text AS status;
		GRANT SELECT ON {writer}.documents TO {writer}`
	dropCounterfeitState = `DROP FUNCTION IF EXISTS {writer}.vector_writer_state();
		DROP TABLE IF EXISTS {writer}.vector_state`
	counterfeitDocumentID = "11111111-1111-1111-1111-111111111111"
)

// metadataFixture is one migrated corpus in a named schema, its owner, and an
// unprivileged writer login whose own schema leads its search path.
type metadataFixture struct {
	dsn    string
	admin  *Client
	roles  grantRoles
	schema string
	owner  *Client
}

func quotedSchema(name string) string {
	return pgx.Identifier{name}.Sanitize()
}

func boundLogin(t testing.TB, dsn, login, schema string, extra ...Option) *Client {
	t.Helper()
	opts := append([]Option{func(config *pgxpool.Config) {
		config.ConnConfig.User = login
		config.ConnConfig.Password = fixtureWriterPassword
	}}, extra...)
	client, err := NewClientWithSchema(t.Context(), dsn, schema, opts...)
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	return client
}

func searchPathOption(path string) Option { return writerFixtureSearchPath(path) }

func maxConnsOption(limit int32) Option {
	return func(config *pgxpool.Config) { config.MaxConns = limit }
}

func newMetadataFixture(t *testing.T, schema string) metadataFixture {
	t.Helper()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	roles := newGrantRoles(t, dsn, "owner", "writer")
	grantExec(t, admin, roles.sql(`CREATE EXTENSION IF NOT EXISTS pgcrypto;
		CREATE ROLE {owner} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {writer} LOGIN PASSWORD 'fixture-password';
		CREATE SCHEMA {writer} AUTHORIZATION {writer};
		CREATE SCHEMA `+quotedSchema(schema)+` AUTHORIZATION {owner};
		GRANT USAGE ON SCHEMA `+quotedSchema(schema)+` TO {writer}`))
	owner := boundLogin(t, dsn, roles.name("owner"), schema)
	require.NoError(t, owner.RunMigrations(t.Context()))
	require.NoError(t, owner.CheckMetadataCorpus(t.Context()))
	grantExec(t, owner, roles.sql(metadataWriterGrants))
	return metadataFixture{dsn: dsn, admin: admin, roles: roles, schema: schema, owner: owner}
}

func (f metadataFixture) writer() string { return f.roles.name("writer") }

// login connects as the writer, bound to schema, with the given options. Its
// default search path is "$user", the metadata schema, then public.
func (f metadataFixture) login(t testing.TB, schema string, extra ...Option) *Client {
	t.Helper()
	opts := append([]Option{searchPathOption(`"$user",` + quotedSchema(f.schema) + `,public`)}, extra...)
	return boundLogin(t, f.dsn, f.writer(), schema, opts...)
}

func (f metadataFixture) exec(t *testing.T, statement string) {
	t.Helper()
	grantExec(t, f.admin, f.roles.sql(statement))
}

func (f metadataFixture) installCounterfeit(t *testing.T, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		f.exec(t, statement)
	}
}

func currentSchema(t testing.TB, client *Client) string {
	t.Helper()
	var name string
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&name))
	return name
}

func currentSchemas(t testing.TB, client *Client) []string {
	t.Helper()
	var names []string
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT current_schemas(false)::text[]`).Scan(&names))
	return names
}

// metadataStatementTracer records every statement a client sends.
type metadataStatementTracer struct {
	mu         sync.Mutex
	statements []string
}

func (r *metadataStatementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, data.SQL)
	return ctx
}

func (*metadataStatementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *metadataStatementTracer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.statements...)
}
