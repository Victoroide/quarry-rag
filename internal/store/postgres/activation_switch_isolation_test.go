package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	activationIsolationMessage = "generation activation requires READ COMMITTED"
	activationDrainMessage     = "drain outstanding hosted manifest work on the original source before activating PostgreSQL"
	activationUnregistered     = "generation activation requires a registered generation"
)

func requireActivationIsolationRefusal(t *testing.T, err error) {
	t.Helper()
	requireCutoverRefusal(t, err)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, activationIsolationMessage, pgErr.Message)
}

func requireActivationDrainRefusal(t *testing.T, err error) {
	t.Helper()
	requireCutoverRefusal(t, err)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, activationDrainMessage, pgErr.Message)
}

func requireActivationUnregisteredRefusal(t *testing.T, err error) {
	t.Helper()
	requireCutoverRefusal(t, err)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, activationUnregistered, pgErr.Message)
}

type writerStateSummary struct {
	active, store, target, host string
}

func readWriterStateSummary(ctx context.Context, t *testing.T, c *Client) writerStateSummary {
	t.Helper()
	var s writerStateSummary
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT active, store, target, host FROM vector_writer_state()`).
		Scan(&s.active, &s.store, &s.target, &s.host))
	return s
}

func migrationHistorySnapshot(ctx context.Context, t *testing.T, c *Client) string {
	t.Helper()
	var history string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(jsonb_build_array(version, name, checksum, applied_at) ORDER BY version), '[]'::jsonb)::text
		FROM schema_migrations`).Scan(&history))
	return history
}

func cutoverFunctionSource(ctx context.Context, t *testing.T, c *Client) string {
	t.Helper()
	var src string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT prosrc FROM pg_proc WHERE oid = 'guard_hosted_manifest_cutover()'::regprocedure`).Scan(&src))
	return src
}

type staleSwitchCase struct {
	name       string
	dest       string
	setup      func(ctx context.Context, t *testing.T, f activeBindingFixture)
	concurrent func(ctx context.Context, t *testing.T, f activeBindingFixture)
}

func runStaleSwitchCase(t *testing.T, f activeBindingFixture, level pgx.TxIsoLevel, tc staleSwitchCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	tc.setup(ctx, t, f)

	tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var count int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM vector_generations`).Scan(&count))

	if tc.concurrent != nil {
		tc.concurrent(ctx, t, f)
	}

	before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
	countsBefore, err := f.owner.HostedManifestCutoverCounts(ctx)
	require.NoError(t, err)
	writerBefore := readWriterStateSummary(ctx, t, f.owner)

	_, err = tx.Exec(ctx, updateCutoverGeneration, tc.dest)
	requireActivationIsolationRefusal(t, err)
	require.NoError(t, tx.Rollback(ctx))

	require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
	countsAfter, err := f.owner.HostedManifestCutoverCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, countsBefore, countsAfter)
	require.Equal(t, writerBefore, readWriterStateSummary(ctx, t, f.owner))
}

func storeChangeStaleCase() staleSwitchCase {
	return staleSwitchCase{
		name: "store change",
		dest: "g2",
		setup: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
			grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
			seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
			grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")
		},
		concurrent: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
			_, err := f.reindex.Pool.Exec(ctx, `UPDATE vector_generations SET store = 'postgres', target = 'chunk_vectors_g2', host = '' WHERE name = 'g2'`)
			require.NoError(t, err)
		},
	}
}

// newSchemaScopedFixture is the active binding fixture for a corpus bound to a
// named metadata schema, with the documented reindex grants on its login.
func newSchemaScopedFixture(t *testing.T, schema string) activeBindingFixture {
	t.Helper()
	f := newMetadataFixture(t, schema)
	return activeBindingFixture{dsn: f.dsn, owner: f.owner, reindex: f.login(t, schema)}
}

func TestActivationSwitchRequiresReadCommitted(t *testing.T) {
	parallelDatabaseTest(t)

	cases := []staleSwitchCase{
		storeChangeStaleCase(),
		{
			name: "delete",
			dest: "g2",
			setup: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
				seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")
			},
			concurrent: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				grantExecContext(ctx, t, f.owner, `DELETE FROM vector_generations WHERE name = 'g2'`)
			},
		},
		{
			name: "insert",
			dest: "g2",
			setup: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
				seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
			},
			concurrent: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				_, err := f.reindex.Pool.Exec(ctx, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")
				require.NoError(t, err)
			},
		},
		{
			name: "rename",
			dest: "g2",
			setup: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
				seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "g3", "postgres", "chunk_vectors_g3", "", "staging")
			},
			concurrent: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				_, err := f.reindex.Pool.Exec(ctx, `UPDATE vector_generations SET name = 'g2' WHERE name = 'g3'`)
				require.NoError(t, err)
			},
		},
		{
			name: "legacy insert",
			dest: LegacyGeneration,
			setup: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "active")
				grantExecContext(ctx, t, f.owner, updateCutoverGeneration, "g2")
				seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
			},
			concurrent: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				_, err := f.reindex.Pool.Exec(ctx, insertRegistryRow, LegacyGeneration, "postgres", "chunk_vectors", "", "staging")
				require.NoError(t, err)
			},
		},
		{
			name: "pinecone no change",
			dest: "g2",
			setup: func(ctx context.Context, t *testing.T, f activeBindingFixture) {
				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")
			},
		},
	}

	levels := []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable}
	for _, level := range levels {
		t.Run(string(level), func(t *testing.T) {
			parallelDatabaseTest(t)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					parallelDatabaseTest(t)
					runStaleSwitchCase(t, newActiveBindingFixture(t), level, tc)
				})
			}
		})
	}

	t.Run("named schema", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, level := range levels {
			t.Run(string(level), func(t *testing.T) {
				parallelDatabaseTest(t)
				runStaleSwitchCase(t, newSchemaScopedFixture(t, "Switch Scope"), level, storeChangeStaleCase())
			})
		}
	})

	t.Run("after skipped 047-049", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		owner := migrationTestClient(t, dsn)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		applyMigrationsExcept(t, owner, 47, 48, 49, activationSwitchMigration)
		require.NoError(t, owner.RunMigrations(ctx))
		requireRecordedMigrations(t, owner)

		roles := newGrantRoles(t, dsn, "reindex")
		grantExec(t, owner, roles.sql(`CREATE ROLE {reindex};
			GRANT SELECT, INSERT, UPDATE ON vector_generations TO {reindex};
			GRANT SELECT, UPDATE ON vector_state TO {reindex}`))
		f := activeBindingFixture{
			dsn:     dsn,
			owner:   owner,
			reindex: grantRoleClient(t, dsn, roles.sql(`SET ROLE {reindex}`)),
		}
		runStaleSwitchCase(t, f, pgx.RepeatableRead, storeChangeStaleCase())
	})
}

func TestActivationSwitchReadCommittedRechecks(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("store change", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")

		tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		var count int
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM vector_generations`).Scan(&count))

		_, err = f.reindex.Pool.Exec(ctx, `UPDATE vector_generations SET store = 'postgres', target = 'chunk_vectors_g2', host = '' WHERE name = 'g2'`)
		require.NoError(t, err)

		before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
		countsBefore, err := f.owner.HostedManifestCutoverCounts(ctx)
		require.NoError(t, err)
		writerBefore := readWriterStateSummary(ctx, t, f.owner)

		_, err = tx.Exec(ctx, updateCutoverGeneration, "g2")
		requireActivationDrainRefusal(t, err)
		require.NoError(t, tx.Rollback(ctx))

		require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
		countsAfter, err := f.owner.HostedManifestCutoverCounts(ctx)
		require.NoError(t, err)
		require.Equal(t, countsBefore, countsAfter)
		require.Equal(t, writerBefore, readWriterStateSummary(ctx, t, f.owner))
	})

	t.Run("waits for writer", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")

		writer, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = writer.Rollback(context.WithoutCancel(ctx)) }()
		switcher, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = switcher.Rollback(context.WithoutCancel(ctx)) }()

		writerPID := writer.Conn().PgConn().PID()
		switcherPID := switcher.Conn().PgConn().PID()
		_, err = writer.Exec(ctx, `UPDATE vector_generations SET store = 'postgres', target = 'chunk_vectors_g2', host = '' WHERE name = 'g2'`)
		require.NoError(t, err)

		waitCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			_, execErr := switcher.Exec(waitCtx, updateCutoverGeneration, "g2")
			done <- execErr
		}()
		defer func() {
			stop()
			for range done {
			}
		}()

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var blocked, waiting, onState bool
			require.NoError(collect, f.owner.Pool.QueryRow(ctx, `SELECT
				$1 = ANY(pg_blocking_pids($2)),
				EXISTS (SELECT 1 FROM pg_locks WHERE pid = $2 AND NOT granted),
				EXISTS (SELECT 1 FROM pg_locks WHERE pid = $2 AND granted AND locktype = 'relation'
					AND relation = to_regclass('vector_state') AND mode = 'RowExclusiveLock')`,
				writerPID, switcherPID).Scan(&blocked, &waiting, &onState))
			require.True(collect, blocked, "switcher must block behind the registry writer")
			require.True(collect, waiting, "switcher must wait in pg_locks")
			require.True(collect, onState, "switcher must hold RowExclusiveLock on vector_state")
		}, 5*time.Second, 10*time.Millisecond)

		require.NoError(t, writer.Commit(ctx))
		select {
		case err = <-done:
		case <-ctx.Done():
			t.Fatal("switch did not return after registry writer committed")
		}
		requireActivationDrainRefusal(t, err)
		require.NoError(t, switcher.Rollback(ctx))
		requireBindingLocksReleased(ctx, t, f.owner, writerPID, switcherPID)

		counts, err := f.owner.HostedManifestCutoverCounts(ctx)
		require.NoError(t, err)
		require.Equal(t, HostedManifestCutoverCounts{Writing: 1}, counts)
		require.Equal(t, writerStateSummary{
			active: LegacyGeneration, store: "pinecone", target: "source", host: "source-host",
		}, readWriterStateSummary(ctx, t, f.owner))
	})

	t.Run("writer after switch", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")

		switcher, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = switcher.Rollback(context.WithoutCancel(ctx)) }()
		writer, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = writer.Rollback(context.WithoutCancel(ctx)) }()

		switcherPID := switcher.Conn().PgConn().PID()
		writerPID := writer.Conn().PgConn().PID()
		_, err = switcher.Exec(ctx, updateCutoverGeneration, "g2")
		require.NoError(t, err)

		waitCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			_, execErr := writer.Exec(waitCtx, `UPDATE vector_generations SET store = 'postgres', target = 'chunk_vectors_g2', host = '' WHERE name = 'g2'`)
			done <- execErr
		}()
		defer func() {
			stop()
			for range done {
			}
		}()

		waitForLegacyBindingLock(ctx, t, f.owner, switcherPID, writerPID)
		require.NoError(t, switcher.Commit(ctx))
		select {
		case err = <-done:
		case <-ctx.Done():
			t.Fatal("registry writer did not return after switch committed")
		}
		requireActiveBindingRefusal(t, err)
		require.NoError(t, writer.Rollback(ctx))
		requireBindingLocksReleased(ctx, t, f.owner, switcherPID, writerPID)
		require.Equal(t, writerStateSummary{
			active: "g2", store: "pinecone", target: "g2-index", host: "g2-host",
		}, readWriterStateSummary(ctx, t, f.owner))
	})

	t.Run("pinecone allowed", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, withJournal := range []bool{false, true} {
			name := "without journal"
			if withJournal {
				name = "with journal"
			}
			t.Run(name, func(t *testing.T) {
				parallelDatabaseTest(t)
				f := newActiveBindingFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()

				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
				if withJournal {
					seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
				}
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")

				tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
				_, err = tx.Exec(ctx, updateCutoverGeneration, "g2")
				require.NoError(t, err)
				require.NoError(t, tx.Commit(ctx))

				require.Equal(t, writerStateSummary{
					active: "g2", store: "pinecone", target: "g2-index", host: "g2-host",
				}, readWriterStateSummary(ctx, t, f.owner))
			})
		}
	})

	t.Run("postgres drained", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")

		tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, updateCutoverGeneration, "g2")
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))

		require.Equal(t, writerStateSummary{
			active: "g2", store: "postgres", target: "chunk_vectors_g2", host: "",
		}, readWriterStateSummary(ctx, t, f.owner))
	})
}

// requireUnchangedAfter runs switchFn and requires the binding, the hosted
// journal counts and the effective writer route to stay as they were.
func requireUnchangedAfter(ctx context.Context, t *testing.T, f activeBindingFixture, switchFn func()) {
	t.Helper()
	before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
	countsBefore, err := f.owner.HostedManifestCutoverCounts(ctx)
	require.NoError(t, err)
	writerBefore := readWriterStateSummary(ctx, t, f.owner)
	switchFn()
	require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
	countsAfter, err := f.owner.HostedManifestCutoverCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, countsBefore, countsAfter)
	require.Equal(t, writerBefore, readWriterStateSummary(ctx, t, f.owner))
}

// bindLegacyForSwitch records the legacy binding and activates a Pinecone
// generation g2, so a hosted writing intent can be journaled in any variant.
func bindLegacyForSwitch(ctx context.Context, t *testing.T, f activeBindingFixture, bind string) {
	t.Helper()
	if bind != "" {
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy(`+bind+`)`)
	}
	bindActiveRoute(ctx, t, f.owner, bindingRoute{name: "g2", store: "pinecone", target: "g2-index", host: "g2-host"}, "staging")
}

func TestActivationSwitchRequiresRegisteredGeneration(t *testing.T) {
	parallelDatabaseTest(t)

	binds := []struct{ name, args string }{
		{name: "legacy postgres", args: `'postgres', 'chunk_vectors', ''`},
		{name: "legacy pinecone", args: `'pinecone', 'source', 'source-host'`},
		{name: "legacy unbound"},
	}
	t.Run("unregistered destination", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, bind := range binds {
			for _, journal := range []string{"none", "writing", "cleanup"} {
				t.Run(bind.name+"/"+journal, func(t *testing.T) {
					parallelDatabaseTest(t)
					f := newActiveBindingFixture(t)
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					bindLegacyForSwitch(ctx, t, f, bind.args)
					seedBindingJournal(ctx, t, f.owner, journal)

					requireUnchangedAfter(ctx, t, f, func() {
						_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, "g9")
						requireActivationUnregisteredRefusal(t, err)
					})
				})
			}
		}
	})

	t.Run("destination deleted before the switch", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		bindLegacyForSwitch(ctx, t, f, `'postgres', 'chunk_vectors', ''`)
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g3", "pinecone", "g3-index", "g3-host", "staging")
		seedBindingJournal(ctx, t, f.owner, "writing")

		tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		var count int
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM vector_generations`).Scan(&count))
		grantExecContext(ctx, t, f.owner, `DELETE FROM vector_generations WHERE name = 'g3'`)

		requireUnchangedAfter(ctx, t, f, func() {
			_, err = tx.Exec(ctx, updateCutoverGeneration, "g3")
			requireActivationUnregisteredRefusal(t, err)
			require.NoError(t, tx.Rollback(ctx))
		})
	})

	t.Run("legacy without a registry row", func(t *testing.T) {
		parallelDatabaseTest(t)
		t.Run("postgres drained", func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bindLegacyForSwitch(ctx, t, f, `'postgres', 'chunk_vectors', ''`)

			_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, LegacyGeneration)
			require.NoError(t, err)
			require.Equal(t, writerStateSummary{
				active: LegacyGeneration, store: "postgres", target: "chunk_vectors", host: "",
			}, readWriterStateSummary(ctx, t, f.owner))
		})
		t.Run("postgres with a journal", func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bindLegacyForSwitch(ctx, t, f, `'postgres', 'chunk_vectors', ''`)
			seedBindingJournal(ctx, t, f.owner, "writing")

			requireUnchangedAfter(ctx, t, f, func() {
				_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, LegacyGeneration)
				requireActivationDrainRefusal(t, err)
			})
		})
		t.Run("pinecone with a journal", func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bindLegacyForSwitch(ctx, t, f, `'pinecone', 'source', 'source-host'`)
			seedBindingJournal(ctx, t, f.owner, "writing")

			_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, LegacyGeneration)
			require.NoError(t, err)
			require.Equal(t, writerStateSummary{
				active: LegacyGeneration, store: "pinecone", target: "source", host: "source-host",
			}, readWriterStateSummary(ctx, t, f.owner))
		})
		t.Run("unbound", func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bindLegacyForSwitch(ctx, t, f, "")

			_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, LegacyGeneration)
			require.NoError(t, err)
			require.Equal(t, LegacyGeneration, readWriterStateSummary(ctx, t, f.owner).active)
		})
	})

	t.Run("registered switch and rollback", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		bindLegacyForSwitch(ctx, t, f, `'pinecone', 'source', 'source-host'`)
		require.Equal(t, writerStateSummary{
			active: "g2", store: "pinecone", target: "g2-index", host: "g2-host",
		}, readWriterStateSummary(ctx, t, f.owner))

		_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, LegacyGeneration)
		require.NoError(t, err)
		_, err = f.reindex.Pool.Exec(ctx, updateCutoverGeneration, "g2")
		require.NoError(t, err)
		require.Equal(t, "g2", readWriterStateSummary(ctx, t, f.owner).active)
	})
}

func TestActivationSwitchNoOpAllowed(t *testing.T) {
	parallelDatabaseTest(t)

	for _, tc := range []struct {
		name  string
		level pgx.TxIsoLevel
	}{
		{name: "rc", level: pgx.ReadCommitted},
		{name: "rr", level: pgx.RepeatableRead},
		{name: "serializable", level: pgx.Serializable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
			seedLegacyBindingManifest(ctx, t, f.owner, "", "writing", "")
			before := vectorBindingSnapshot(ctx, t, f.owner.Pool)

			tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: tc.level})
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			_, err = tx.Exec(ctx, `UPDATE vector_state SET active_generation = active_generation`)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))

			require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
		})
	}

	t.Run("unrelated columns rr", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `UPDATE vector_state SET frozen = TRUE, frozen_at = NOW(), freeze_generation = 'g2'`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE vector_state SET active_profile_hash = 'attested-profile-hash'`)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))

		state, err := f.owner.VectorState(ctx)
		require.NoError(t, err)
		require.True(t, state.Frozen)
		require.Equal(t, "g2", state.FreezeGeneration)
		var profileHash string
		require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT active_profile_hash FROM vector_state`).Scan(&profileHash))
		require.Equal(t, "attested-profile-hash", profileHash)
	})
}

func TestActivationSwitchSupportedPaths(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("rollback", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		owner := migrationTestClient(t, dsn)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		require.NoError(t, owner.RunMigrations(ctx))

		legacy := Generation{
			Name:    LegacyGeneration,
			Store:   "pinecone",
			Target:  "source",
			Host:    "source-host",
			Profile: generationProfile(),
			Origin:  OriginAttested,
		}
		require.NoError(t, owner.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", legacy.Profile))
		_, err := owner.RegisterGeneration(ctx, legacy)
		require.NoError(t, err)
		verifiedGeneration(t, owner, "g2", "digest")

		rrClient, err := NewClient(ctx, dsn, func(cfg *pgxpool.Config) {
			cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rrClient.Close(context.Background())) })

		require.NoError(t, rrClient.ActivateGeneration(ctx, "g2", "digest", 0))
		require.Equal(t, writerStateSummary{
			active: "g2", store: "postgres", target: "chunk_vectors_g2", host: "",
		}, readWriterStateSummary(ctx, t, owner))

		require.NoError(t, rrClient.ThawWriters(ctx))
		require.NoError(t, rrClient.FreezeWriters(ctx, LegacyGeneration))
		require.NoError(t, rrClient.RecordVerification(ctx, LegacyGeneration, "digest", json.RawMessage(`{"passed":true}`)))
		require.NoError(t, rrClient.ActivateGeneration(ctx, LegacyGeneration, "digest", 0))
		require.Equal(t, writerStateSummary{
			active: LegacyGeneration, store: "pinecone", target: "source", host: "source-host",
		}, readWriterStateSummary(ctx, t, owner))
	})
}

func TestActivationSwitchMigrationRefusesInFlightSwitch(t *testing.T) {
	parallelDatabaseTest(t)

	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	applyMigrationsWhere(t, owner, func(version int) bool { return version < activationSwitchMigration })
	historyBefore := migrationHistorySnapshot(ctx, t, owner)
	sourceBefore := cutoverFunctionSource(ctx, t, owner)

	inFlight, err := owner.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	require.NoError(t, err)
	defer func() { _ = inFlight.Rollback(context.WithoutCancel(ctx)) }()
	_, err = inFlight.Exec(ctx, `UPDATE vector_state SET frozen = frozen`)
	require.NoError(t, err)

	err = owner.RunMigrations(ctx)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code)
	require.ErrorContains(t, err, fmt.Sprintf("apply migration %03d: %s", activationSwitchMigration, contentionAdvice))
	require.Equal(t, historyBefore, migrationHistorySnapshot(ctx, t, owner))
	require.Equal(t, sourceBefore, cutoverFunctionSource(ctx, t, owner))

	require.NoError(t, inFlight.Commit(ctx))
	require.NoError(t, owner.RunMigrations(ctx))
	requireRecordedMigrations(t, owner)
	require.NoError(t, owner.RunMigrations(ctx))
	require.Contains(t, cutoverFunctionSource(ctx, t, owner), activationIsolationMessage)

	t.Run("admission share lock", func(t *testing.T) {
		parallelDatabaseTest(t)
		admissionDSN := startTestDatabase(t)
		admissionOwner := migrationTestClient(t, admissionDSN)
		admissionCtx, admissionCancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer admissionCancel()

		applyMigrationsWhere(t, admissionOwner, func(version int) bool { return version < activationSwitchMigration })

		admission, beginErr := admissionOwner.Pool.BeginTx(admissionCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		require.NoError(t, beginErr)
		defer func() { _ = admission.Rollback(context.WithoutCancel(admissionCtx)) }()
		var active string
		require.NoError(t, admission.QueryRow(admissionCtx, `SELECT active FROM vector_writer_state()`).Scan(&active))
		require.Equal(t, LegacyGeneration, active)

		require.NoError(t, admissionOwner.RunMigrations(admissionCtx))
		require.NoError(t, admission.Commit(admissionCtx))
		requireRecordedMigrations(t, admissionOwner)
	})
}

func TestActivationSwitchMigrationKeepsPrivileges(t *testing.T) {
	parallelDatabaseTest(t)

	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	applyMigrationsWhere(t, owner, func(version int) bool { return version < activationSwitchMigration })
	roles := newGrantRoles(t, dsn, "reindex")
	grantExec(t, owner, roles.sql(`CREATE ROLE {reindex};
		GRANT SELECT, INSERT, UPDATE ON vector_generations TO {reindex};
		GRANT SELECT, UPDATE ON vector_state TO {reindex};
		GRANT EXECUTE ON FUNCTION guard_hosted_manifest_cutover() TO {reindex}, PUBLIC`))

	require.NoError(t, owner.RunMigrations(ctx))
	requireRecordedMigrations(t, owner)

	var reindexExec, publicExec bool
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT
		has_function_privilege($1::name, 'guard_hosted_manifest_cutover()', 'EXECUTE'),
		has_function_privilege('public', 'guard_hosted_manifest_cutover()', 'EXECUTE')`,
		roles.name("reindex")).Scan(&reindexExec, &publicExec))
	require.False(t, reindexExec)
	require.False(t, publicExec)

	var nonOwnerGrants int
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) acl
		WHERE n.nspname = current_schema()
		  AND p.proname = 'guard_hosted_manifest_cutover'
		  AND acl.grantee <> p.proowner`).Scan(&nonOwnerGrants))
	require.Zero(t, nonOwnerGrants)

	var secdef bool
	var volatile string
	var config []string
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT p.prosecdef, p.provolatile::text, p.proconfig
		FROM pg_proc p
		WHERE p.oid = 'guard_hosted_manifest_cutover()'::regprocedure`).Scan(&secdef, &volatile, &config))
	require.True(t, secdef)
	require.Equal(t, "v", volatile)
	require.Contains(t, config, "search_path=pg_catalog, pg_temp")

	reindex := grantRoleClient(t, dsn, roles.sql(`SET ROLE {reindex}`))
	_, err := reindex.Pool.Exec(ctx, `SELECT guard_hosted_manifest_cutover()`)
	requireSQLState(t, err, "42501")
}
