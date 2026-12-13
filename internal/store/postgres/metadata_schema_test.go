package postgres

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	enableBarrier  = `UPDATE vector_state SET writer_operations_enabled=TRUE`
	disableBarrier = `UPDATE vector_state SET writer_operations_enabled=FALSE`
)

func journalRows(ctx context.Context, t testing.TB, client *Client, relation string) int {
	t.Helper()
	var count int
	require.NoError(t, client.Pool.QueryRow(ctx, `SELECT count(*) FROM `+relation).Scan(&count))
	return count
}

func requireFrozen(ctx context.Context, t testing.TB, client *Client, want bool) {
	t.Helper()
	state, err := client.VectorState(ctx)
	require.NoError(t, err)
	require.Equal(t, want, state.Frozen)
}

func TestMetadataSchemaIgnoresCounterfeitLeadingSchema(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	f.installCounterfeit(t, counterfeitState, counterfeitGate, counterfeitJournal, counterfeitDocuments)
	realID := domain.DocumentID(uuid.NewString())
	require.NoError(t, f.owner.InsertDocument(ctx, domain.Document{ID: realID, Content: "real content"}))
	grantExec(t, f.owner, enableBarrier)

	unbound := f.login(t, "")
	counterfeit, err := unbound.GetDocument(ctx, counterfeitDocumentID)
	require.NoError(t, err)
	require.NotNil(t, counterfeit, "the login's own schema must shadow the corpus without the setting")

	bound := f.login(t, "Mixed Metadata")
	require.Equal(t, "Mixed Metadata", bound.MetadataSchema())
	require.Equal(t, "Mixed Metadata", currentSchema(t, bound))
	hidden, err := bound.GetDocument(ctx, counterfeitDocumentID)
	require.NoError(t, err)
	require.Nil(t, hidden)
	stored, err := bound.GetDocument(ctx, realID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, "real content", stored.Content)

	require.NoError(t, bound.WritersOpen(ctx))
	callbacks := 0
	require.NoError(t, bound.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
		callbacks++
		require.Equal(t, 1, journalRows(ctx, t, f.owner, "vector_writer_operations"), "the reservation belongs to the corpus")
		return nil
	}))
	require.Equal(t, 1, callbacks)
	require.NoError(t, bound.FreezeWriters(ctx, "next"))
	requireFrozen(ctx, t, f.owner, true)
	var frozen bool
	var rows int
	require.NoError(t, f.admin.Pool.QueryRow(ctx, f.roles.sql(`SELECT count(*), COALESCE(bool_or(frozen), FALSE) FROM {writer}.vector_state`)).Scan(&rows, &frozen))
	require.Equal(t, 1, rows)
	require.False(t, frozen, "freeze must not reach the counterfeit state")
	require.Equal(t, 0, journalRows(ctx, t, f.admin, f.roles.sql(`{writer}.vector_writer_operations`)), "no reservation may land in the counterfeit")
	require.NoError(t, bound.ThawWriters(ctx))
	requireFrozen(ctx, t, f.owner, false)
}

func TestMetadataSchemaSelectsNamedCorpusInEitherOrder(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	roles := newGrantRoles(t, dsn, "owner_a", "owner_b", "writer")
	grantExec(t, admin, roles.sql(`CREATE EXTENSION IF NOT EXISTS pgcrypto;
		CREATE ROLE {owner_a} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {owner_b} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {writer} LOGIN PASSWORD 'fixture-password';
		CREATE SCHEMA corpus_a AUTHORIZATION {owner_a};
		CREATE SCHEMA corpus_b AUTHORIZATION {owner_b};
		GRANT USAGE ON SCHEMA corpus_a, corpus_b TO {writer}`))
	corpora := map[string]*Client{
		"corpus_a": boundLogin(t, dsn, roles.name("owner_a"), "corpus_a"),
		"corpus_b": boundLogin(t, dsn, roles.name("owner_b"), "corpus_b"),
	}
	for _, owner := range corpora {
		require.NoError(t, owner.RunMigrations(ctx))
		grantExec(t, owner, roles.sql(metadataWriterGrants))
	}
	for _, path := range []string{"corpus_a,corpus_b,public", "corpus_b,corpus_a,public"} {
		for _, selected := range []string{"corpus_a", "corpus_b"} {
			other := map[string]string{"corpus_a": "corpus_b", "corpus_b": "corpus_a"}[selected]
			t.Run(path+"/"+selected, func(t *testing.T) {
				ctx := t.Context()
				writer := boundLogin(t, dsn, roles.name("writer"), selected, searchPathOption(path))
				require.Equal(t, selected, currentSchema(t, writer))
				grantExec(t, corpora[selected], enableBarrier)
				defer grantExec(t, corpora[selected], disableBarrier)
				require.NoError(t, writer.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
					require.Equal(t, 1, journalRows(ctx, t, corpora[selected], selected+".vector_writer_operations"))
					require.Equal(t, 0, journalRows(ctx, t, corpora[other], other+".vector_writer_operations"))
					return nil
				}))
				require.NoError(t, writer.FreezeWriters(ctx, "next"))
				requireFrozen(ctx, t, corpora[selected], true)
				requireFrozen(ctx, t, corpora[other], false)
				require.NoError(t, writer.ThawWriters(ctx))
				requireFrozen(ctx, t, corpora[selected], false)
			})
		}
	}
}

func TestMetadataSchemaQuotedAndMixedCaseNames(t *testing.T) {
	for _, name := range []string{"Mixed Metadata", `Quote"d`, "UPPER", "métadonnées", strings.Repeat("é", 31) + "a"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newMetadataFixture(t, name)
			grantExec(t, f.owner, enableBarrier)
			writer := f.login(t, name)
			require.Equal(t, name, currentSchema(t, writer))
			require.NoError(t, writer.CheckMetadataCorpus(ctx))
			require.NoError(t, writer.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(context.Context) error {
				require.Equal(t, 1, journalRows(ctx, t, f.owner, "vector_writer_operations"))
				return nil
			}))
			require.NoError(t, writer.FreezeWriters(ctx, "next"))
			requireFrozen(ctx, t, f.owner, true)
			require.NoError(t, writer.ThawWriters(ctx))
		})
	}
}

func TestMetadataSchemaRefusesMissingOrUnusableSchema(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	f.exec(t, `CREATE SCHEMA "Hidden Secret" AUTHORIZATION {owner};
		CREATE SCHEMA "Revoked Secret" AUTHORIZATION {owner};
		GRANT USAGE ON SCHEMA "Revoked Secret" TO {writer};
		REVOKE USAGE ON SCHEMA "Revoked Secret" FROM {writer}`)
	secrets := []string{f.writer(), fixtureWriterPassword, f.admin.Pool.Config().ConnConfig.Database}
	for _, schema := range []string{"Absent Secret", "Hidden Secret", "Revoked Secret"} {
		t.Run(schema, func(t *testing.T) {
			_, err := NewClientWithSchema(ctx, f.dsn, schema, func(config *pgxpool.Config) {
				config.ConnConfig.User = f.writer()
				config.ConnConfig.Password = fixtureWriterPassword
			})
			require.ErrorIs(t, err, ErrMetadataSchema)
			require.NotErrorIs(t, err, ErrConnect)
			require.NotContains(t, err.Error(), "Secret")
			for _, secret := range secrets {
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
}

func TestMetadataSchemaRefusesAfterUsageRevoked(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := f.login(t, "Mixed Metadata", maxConnsOption(1))
	require.NoError(t, writer.WritersOpen(ctx))
	f.exec(t, `REVOKE USAGE ON SCHEMA "Mixed Metadata" FROM {writer}`)

	err := writer.WritersOpen(ctx)
	require.ErrorIs(t, err, ErrMetadataSchema, "an existing connection must refuse admission")
	require.NotErrorIs(t, err, ErrConnect)
	require.NotContains(t, err.Error(), "Mixed")
	writer.Pool.Reset()
	pingErr := writer.Ping(ctx)
	require.ErrorIs(t, pingErr, ErrMetadataSchema, "a new connection must refuse the schema")
	require.NotErrorIs(t, pingErr, ErrConnect)

	f.exec(t, `GRANT USAGE ON SCHEMA "Mixed Metadata" TO {writer}`)
	require.NoError(t, writer.Ping(ctx))
	require.NoError(t, writer.WritersOpen(ctx))
}

func TestMetadataSchemaRenamedWhileRunning(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := f.login(t, "Mixed Metadata", maxConnsOption(1))
	require.NoError(t, writer.WritersOpen(ctx))
	f.exec(t, `ALTER SCHEMA "Mixed Metadata" RENAME TO "Renamed Metadata"`)

	require.ErrorIs(t, writer.WritersOpen(ctx), ErrMetadataSchema, "admission on an old connection must refuse")
	writer.Pool.Reset()
	require.ErrorIs(t, writer.Ping(ctx), ErrMetadataSchema, "new connections must refuse the old name")

	restarted := boundLogin(t, f.dsn, f.writer(), "Renamed Metadata", searchPathOption(`"$user","Renamed Metadata",public`))
	require.NoError(t, restarted.CheckMetadataCorpus(ctx))
	require.NoError(t, restarted.WritersOpen(ctx))
}

func TestMetadataSchemaCheckRequiresMigratedCorpus(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	grantExec(t, admin, `CREATE SCHEMA "Empty Corpus"`)
	client, err := NewClientWithSchema(ctx, dsn, "Empty Corpus")
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	corpusErr := client.CheckMetadataCorpus(ctx)
	require.ErrorIs(t, corpusErr, ErrMetadataSchema)
	require.NotErrorIs(t, corpusErr, ErrConnect)
	_, err = NewCorpusClient(ctx, dsn, "Empty Corpus")
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorIs(t, err, ErrConnect)
	require.NotContains(t, err.Error(), "Empty Corpus")

	require.NoError(t, client.RunMigrations(ctx))
	require.NoError(t, client.CheckMetadataCorpus(ctx))
	checked, err := NewCorpusClient(ctx, dsn, "Empty Corpus")
	require.NoError(t, err)
	t.Cleanup(checked.Pool.Close)
	var migrated bool
	require.NoError(t, admin.Pool.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&migrated))
	require.False(t, migrated, "migrations must land in the named schema only")
}

func TestMetadataSchemaRefusesResolutionMismatch(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := f.login(t, "Mixed Metadata", maxConnsOption(1))
	shifted := f.roles.sql(`SET LOCAL search_path = {writer}, "Mixed Metadata"`)
	for _, test := range []struct {
		name  string
		setup []string
		drop  string
	}{
		{name: "gate and state", setup: []string{counterfeitState, counterfeitGate}, drop: dropCounterfeitState},
		{name: "state-shadowed", setup: []string{counterfeitState}, drop: `DROP TABLE {writer}.vector_state`},
		{name: "gate-shadowed", setup: []string{counterfeitGate}, drop: `DROP FUNCTION {writer}.vector_writer_state()`},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			f.installCounterfeit(t, test.setup...)
			defer f.exec(t, test.drop)

			tx, err := writer.Pool.Begin(ctx)
			require.NoError(t, err)
			defer rollbackFencedWriterTx(ctx, tx)
			_, err = tx.Exec(ctx, shifted)
			require.NoError(t, err)
			require.ErrorIs(t, writer.gateWriter(ctx, tx), ErrMetadataSchema)
			_, err = writer.writerOperationSchema(ctx, tx)
			require.ErrorIs(t, err, ErrMetadataSchema)
			require.NoError(t, tx.Rollback(ctx))

			tx, err = writer.Pool.Begin(ctx)
			require.NoError(t, err)
			defer rollbackFencedWriterTx(ctx, tx)
			_, err = tx.Exec(ctx, shifted)
			require.NoError(t, err)
			require.ErrorIs(t, writer.gateHeldRecoveryWriter(ctx, tx), ErrMetadataSchema)
			require.NoError(t, tx.Rollback(ctx))

			// The pooled session's own path now leads with the counterfeit schema,
			// so the check at acquisition refuses before the gate is read.
			setPath := func(statement string) {
				conn, acquireErr := writer.Pool.Acquire(ctx)
				require.NoError(t, acquireErr)
				defer conn.Release()
				_, execErr := conn.Exec(ctx, f.roles.sql(statement))
				require.NoError(t, execErr)
			}
			setPath(`SET search_path = {writer}, "Mixed Metadata"`)
			require.ErrorIs(t, writer.FreezeWriters(ctx, "next"), ErrMetadataSchema)
			setPath(`RESET search_path`)
			requireFrozen(ctx, t, f.owner, false)
		})
	}
}

func TestMetadataSchemaRefusesUnresolvedGate(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	bound := f.login(t, "Mixed Metadata")
	unbound := f.login(t, "")
	for _, client := range []*Client{bound, unbound} {
		tx, err := client.Pool.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `SET LOCAL search_path = pg_catalog`)
		require.NoError(t, err)
		schema, err := client.writerOperationSchema(ctx, tx)
		if client.MetadataSchema() == "" {
			require.NoError(t, err)
			require.Empty(t, schema, "without the setting, neither object resolving is a legacy schema")
		} else {
			require.ErrorIs(t, err, ErrMetadataSchema, "with the setting, neither object resolving must refuse")
			require.ErrorIs(t, client.gateWriter(ctx, tx), ErrMetadataSchema)
		}
		require.NoError(t, tx.Rollback(ctx))
	}
}

func TestMetadataSchemaUnsetKeepsResolvedGateRule(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	grantExec(t, f.owner, enableBarrier)
	admission := func(schema string) (statements []string, connects int32) {
		ctx := t.Context()
		var opened atomic.Int32
		tracer := &metadataStatementTracer{}
		writer := f.login(t, schema, WithQueryTracer(tracer), func(config *pgxpool.Config) {
			config.ConnConfig.AfterConnect = func(context.Context, *pgconn.PgConn) error {
				opened.Add(1)
				return nil
			}
		})
		before, connects := len(tracer.snapshot()), opened.Load()
		require.NoError(t, writer.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(context.Context) error { return nil }))
		return tracer.snapshot()[before:], connects
	}
	unset, unsetConnects := admission("")
	bound, boundConnects := admission("Mixed Metadata")
	require.Equal(t, int32(1), unsetConnects, "without the setting, only the pool connects")
	require.Equal(t, int32(2), boundConnects, "with the setting, the login path is probed once")
	// The resolution check shares the gate statement, so an admission sends the
	// same number of statements with or without the setting, apart from the
	// schema check that precedes each acquisition.
	checks := 0
	remaining := make([]string, 0, len(bound))
	for _, statement := range bound {
		if statement == currentSchemaQuery {
			checks++
			continue
		}
		remaining = append(remaining, statement)
	}
	require.Positive(t, checks, "a bound pool checks the schema when it hands out a connection")
	require.Len(t, remaining, len(unset), strings.Join(bound, "\n"))
	resolving := func(statements []string) (count int) {
		for _, statement := range statements {
			if strings.Contains(statement, "pg_catalog.to_regprocedure('vector_writer_state()')") {
				count++
			}
		}
		return count
	}
	require.Zero(t, resolving(unset))
	require.Equal(t, 1, resolving(bound))
}

func TestMetadataSchemaFreezeStateReads(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	// refusedFreeze returns the statements of a freeze refused because the
	// writers are already frozen for another generation.
	refusedFreeze := func(schema string) []string {
		ctx := t.Context()
		tracer := &metadataStatementTracer{}
		writer := f.login(t, schema, WithQueryTracer(tracer))
		require.NoError(t, writer.FreezeWriters(ctx, "first"))
		// Thaw before returning: the test context is canceled before cleanups
		// run, and the second login must find the corpus thawed.
		defer func() { require.NoError(t, writer.ThawWriters(ctx)) }()
		before := len(tracer.snapshot())
		require.EqualError(t, writer.FreezeWriters(ctx, "second"), `postgres: writers are already frozen for generation "first"`)
		return tracer.snapshot()[before:]
	}
	const resolved = `"Mixed Metadata".vector_state`
	unqualified := regexp.MustCompile(`\b(FROM|UPDATE)\s+vector_state\b`)
	for _, schema := range []string{"", "Mixed Metadata"} {
		var reads, locks int
		for _, statement := range refusedFreeze(schema) {
			require.NotRegexp(t, unqualified, statement, "every vector state statement of the freeze names the resolved schema")
			switch {
			case strings.Contains(statement, vectorStateColumns):
				reads++
				require.True(t, strings.HasSuffix(statement, " FROM "+resolved), statement)
			case strings.Contains(statement, "vector_state s WHERE singleton FOR UPDATE"):
				locks++
				require.Contains(t, statement, "FROM "+resolved+" s WHERE singleton FOR UPDATE")
			}
		}
		require.Equal(t, 1, reads, "only the fixture guard reads the vector state; the already-frozen report uses the locked row")
		require.Equal(t, 1, locks)
	}
}

func TestMetadataSchemaReindexAndWriterOperationGrants(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := f.login(t, "Mixed Metadata")
	require.NoError(t, writer.FreezeWriters(ctx, "next"))
	require.NoError(t, writer.ThawWriters(ctx))
	release, err := writer.AcquireWriter(ctx)
	require.NoError(t, err)
	release()
	require.NoError(t, writer.WritersOpen(ctx))
	grantExec(t, f.owner, enableBarrier)
	require.NoError(t, writer.RunWriterOperation(ctx, domain.WriterOperationDelete, "document", func(ctx context.Context) error {
		require.Equal(t, 1, journalRows(ctx, t, f.owner, "vector_writer_operations"))
		return nil
	}))
	grantExec(t, f.owner, disableBarrier)
	require.NoError(t, writer.RunWriterOperation(ctx, domain.WriterOperationDelete, "document", func(context.Context) error { return nil }))
}

func TestMetadataSchemaBothBarrierModes(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled bool
	}{{"legacy session barrier", false}, {"durable reservation", true}} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := t.Context()
			f := newMetadataFixture(t, "Mixed Metadata")
			f.installCounterfeit(t, counterfeitState, counterfeitGate, counterfeitJournal, counterfeitAttempts)
			if mode.enabled {
				grantExec(t, f.owner, enableBarrier)
			}
			writer := f.login(t, "Mixed Metadata")
			var inside int
			target := domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: "ns-bound"}
			require.NoError(t, writer.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
				inside = journalRows(ctx, t, f.owner, "vector_writer_operations")
				return domain.DispatchExternalWriter(ctx, target, func(context.Context) (domain.ExternalWriterReply, error) {
					return domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}, nil
				})
			}))
			want := 0
			if mode.enabled {
				want = 1
			}
			require.Equal(t, want, inside)
			require.Zero(t, journalRows(ctx, t, f.admin, f.roles.sql(`{writer}.vector_writer_operations`)))
			require.Zero(t, journalRows(ctx, t, f.admin, f.roles.sql(`{writer}.vector_writer_operation_attempts`)))
			if mode.enabled {
				var released, attempts int
				require.NoError(t, f.owner.Pool.QueryRow(ctx,
					`SELECT count(*) FROM vector_writer_operations WHERE released_at IS NOT NULL`).Scan(&released))
				require.Equal(t, 1, released)
				require.NoError(t, f.owner.Pool.QueryRow(ctx,
					`SELECT count(*) FROM vector_writer_operation_attempts
					 WHERE provider = 'pinecone' AND namespace = 'ns-bound'
					   AND outcome = 'acknowledged' AND replied_at IS NOT NULL`).Scan(&attempts))
				require.Equal(t, 1, attempts)
				grantExec(t, f.owner, `DELETE FROM vector_writer_operations`)
			}
			require.NoError(t, writer.FreezeWriters(ctx, "next"))
			requireFrozen(ctx, t, f.owner, true)
			require.NoError(t, writer.ThawWriters(ctx))
		})
	}
}

func TestMetadataSchemaSurvivesReset(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := f.login(t, "Mixed Metadata", maxConnsOption(1))
	conn, err := writer.Pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	for _, reset := range []string{`RESET search_path`, `RESET ALL`, `DISCARD ALL`} {
		_, err = conn.Exec(ctx, `SET search_path = pg_catalog`, pgx.QueryExecModeSimpleProtocol)
		require.NoError(t, err)
		_, err = conn.Exec(ctx, reset, pgx.QueryExecModeSimpleProtocol)
		require.NoError(t, err, reset)
		var name string
		require.NoError(t, conn.QueryRow(ctx, `SELECT current_schema()`, pgx.QueryExecModeSimpleProtocol).Scan(&name))
		require.Equal(t, "Mixed Metadata", name, reset)
	}
}

func TestMetadataSchemaDedicatedSessions(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := f.login(t, "Mixed Metadata")
	sessionSchema := func(conn interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) string {
		var name string
		require.NoError(t, conn.QueryRow(ctx, `SELECT current_schema()`).Scan(&name))
		return name
	}
	fence, err := writer.FenceGeneration(ctx, "next")
	require.NoError(t, err)
	require.Equal(t, "Mixed Metadata", sessionSchema(fence.conn))
	fence.Close(ctx)
	guard, release, err := writer.AcquireHeldRecoveryWriter(ctx)
	require.NoError(t, err)
	require.Equal(t, "Mixed Metadata", sessionSchema(guard))
	release()
	direct, err := pgx.ConnectConfig(ctx, writer.Pool.Config().ConnConfig)
	require.NoError(t, err)
	require.Equal(t, "Mixed Metadata", sessionSchema(direct))
	require.NoError(t, direct.Close(ctx))

	f.exec(t, `REVOKE USAGE ON SCHEMA "Mixed Metadata" FROM {writer}`)
	_, err = writer.FenceGeneration(ctx, "next")
	require.ErrorIs(t, err, ErrMetadataSchema)
	_, release, err = writer.AcquireHeldRecoveryWriter(ctx)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.Nil(t, release)
	_, err = writer.AcquireWriter(ctx)
	require.ErrorIs(t, err, ErrMetadataSchema)
	_, err = pgx.ConnectConfig(ctx, writer.Pool.Config().ConnConfig)
	require.ErrorIs(t, err, ErrMetadataSchema)
}

func TestMetadataSchemaEmptyLoginPath(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	f.exec(t, `ALTER ROLE {writer} SET search_path = ''`)
	writer := boundLogin(t, f.dsn, f.writer(), "Mixed Metadata")
	require.Equal(t, []string{"Mixed Metadata"}, currentSchemas(t, writer))
	require.NoError(t, writer.CheckMetadataCorpus(t.Context()))
}

func TestMetadataSchemaKeepsRestOfPath(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	f.exec(t, `CREATE TYPE public.metadata_probe_kind AS ENUM ('a')`)
	writer := f.login(t, "Mixed Metadata", searchPathOption(`"$user", public`))
	schemas := currentSchemas(t, writer)
	require.Equal(t, "Mixed Metadata", schemas[0])
	require.Contains(t, schemas, "public")
	var kind string
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT 'a'::metadata_probe_kind::text`).Scan(&kind))
	require.Equal(t, "a", kind)
}

func TestMetadataSchemaRespectsDSNSearchPath(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	writer := boundLogin(t, f.dsn, f.writer(), "Mixed Metadata", func(config *pgxpool.Config) {
		config.ConnConfig.RuntimeParams["options"] = "-c search_path=public"
	})
	var path string
	require.NoError(t, writer.Pool.QueryRow(t.Context(), `SELECT current_setting('search_path')`).Scan(&path))
	require.Equal(t, `"Mixed Metadata", public`, path)
	require.Equal(t, "Mixed Metadata", currentSchema(t, writer))
}

func TestMetadataSchemaChainsAfterConnect(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	var calls atomic.Int32
	hook := func(config *pgxpool.Config) {
		config.ConnConfig.AfterConnect = func(context.Context, *pgconn.PgConn) error {
			calls.Add(1)
			return nil
		}
	}
	writer := f.login(t, "Mixed Metadata", hook)
	require.Equal(t, int32(2), calls.Load(), "the probe and the pooled connection both run the existing hook")
	require.Equal(t, "Mixed Metadata", currentSchema(t, writer))

	calls.Store(0)
	_, err := NewClientWithSchema(t.Context(), f.dsn, "Absent Secret", func(config *pgxpool.Config) {
		config.ConnConfig.User = f.writer()
		config.ConnConfig.Password = fixtureWriterPassword
	}, hook)
	require.ErrorIs(t, err, ErrMetadataSchema)
	// The probe runs the existing hook once; a second call can only come from
	// the pooled connection that the schema check then refuses.
	require.GreaterOrEqual(t, calls.Load(), int32(2), "the existing hook runs before the schema check refuses the pooled connection")
}

func TestMetadataSchemaConcurrentCorpusMigrations(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	grantExec(t, admin, `CREATE SCHEMA corpus_a; CREATE SCHEMA corpus_b`)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, schema := range []string{"corpus_a", "corpus_b"} {
		client, err := NewClientWithSchema(ctx, dsn, schema)
		require.NoError(t, err)
		t.Cleanup(client.Pool.Close)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = client.RunMigrations(ctx)
			if errs[i] == nil {
				errs[i] = client.CheckMetadataCorpus(ctx)
			}
		}()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
}

func TestNewClientWithSchemaAuthenticationFailure(t *testing.T) {
	isolatePostgresEnv(t)
	const schema = "Secret Schema"
	base, err := url.Parse(startTestDatabase(t))
	require.NoError(t, err)
	password, ok := base.User.Password()
	require.True(t, ok, "the test database connection string carries a password")
	user, database := base.User.Username(), strings.TrimPrefix(base.Path, "/")

	admin, err := NewClient(t.Context(), base.String())
	require.NoError(t, err)
	t.Cleanup(admin.Pool.Close)
	_, err = admin.Pool.Exec(t.Context(), `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	owner, err := NewClientWithSchema(t.Context(), base.String(), schema)
	require.NoError(t, err)
	t.Cleanup(owner.Pool.Close)
	require.NoError(t, owner.RunMigrations(t.Context()))

	wrong := *base
	wrong.User = url.UserPassword(user, password+"-wrong")

	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	unsetClient, unsetErr := NewClient(ctx, wrong.String())
	require.Nil(t, unsetClient)
	setClient, setErr := NewClientWithSchema(ctx, wrong.String(), schema)
	require.Nil(t, setClient)

	require.EqualError(t, setErr, pingPrefix+"server error SQLSTATE 28P01")
	require.Equal(t, unsetErr.Error(), setErr.Error())
	require.ErrorIs(t, setErr, ErrConnect)
	require.NotErrorIs(t, setErr, ErrMetadataSchema)
	require.NotErrorAs(t, setErr, new(*pgconn.ConnectError))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, setErr, &pgErr)
	require.Equal(t, "28P01", pgErr.Code)
	require.Empty(t, pgErr.Message)
	require.Empty(t, pgErr.Detail)
	require.Empty(t, pgErr.Hint)
	for _, value := range []string{user, password, database, schema, "Secret", base.Hostname(), base.Port()} {
		require.NotContains(t, setErr.Error(), value)
		require.NotContains(t, fmt.Sprintf("%+v", setErr), value)
	}
}
