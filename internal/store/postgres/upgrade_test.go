package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// waitUntilBlocking returns when another session waits for a lock of tx.
func waitUntilBlocking(ctx context.Context, t *testing.T, c *Client, tx pgx.Tx) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waits bool
		err := c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::int=ANY(pg_blocking_pids(pid)))`, tx.Conn().PgConn().PID()).Scan(&waits)
		return err == nil && waits
	}, 10*time.Second, 5*time.Millisecond)
}

// A completion has locked its document and written its chunks when a new server
// applies 056 and 057. It still has to update the document.
func TestUpgradeLetsARunningCompletionFinish(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	storeCut(ctx, t, c, "The pump runs at 4 bar. The valve opens at 6 bar.", 40)
	grantExec(t, c, `ALTER TABLE documents DROP COLUMN table_rows`)
	grantExec(t, c, `ALTER TABLE chunks DROP COLUMN table_row_first, DROP COLUMN table_row_last`)
	grantExec(t, c, `DROP INDEX idx_documents_fingerprint`)
	grantExec(t, c, `DELETE FROM schema_migrations WHERE version IN (56,57)`)
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackIngestTx(ctx, tx)
	var id string
	require.NoError(t, tx.QueryRow(ctx, `SELECT id::text FROM documents LIMIT 1 FOR UPDATE`).Scan(&id))
	_, err = tx.Exec(ctx, `UPDATE chunks SET token_count=token_count WHERE document_id=$1`, id)
	require.NoError(t, err)
	migrated := make(chan error, 1)
	go func() { migrated <- c.RunMigrations(ctx) }()
	waitUntilBlocking(ctx, t, c, tx)
	_, err = tx.Exec(ctx, `UPDATE documents SET updated_at=NOW() WHERE id=$1`, id)
	require.NoError(t, err, "the completion of the old server")
	require.NoError(t, tx.Commit(ctx))
	require.NoError(t, <-migrated, "the start of the new server")
	requireRecordedMigrations(t, c)
}

// A search reads chunks before documents. Migration 055 locks documents and 057 both.
func TestUpgradeLetsASearchOfAnOldReplicaFinish(t *testing.T) {
	for name, newest := range map[string]int{"before 055": 54, "after 055": 55} {
		t.Run(name, func(t *testing.T) {
			c, ctx := migrationTestClient(t, startTestDatabase(t)), t.Context()
			applyMigrationPrefix(t, c, newest)
			search, err := c.Pool.Begin(ctx)
			require.NoError(t, err)
			defer rollbackIngestTx(ctx, search)
			_, err = search.Exec(ctx, `SELECT count(*) FROM chunks`)
			require.NoError(t, err)
			migrated := make(chan error, 1)
			go func() { migrated <- c.RunMigrations(ctx) }()
			waitUntilBlocking(ctx, t, c, search)
			_, err = search.Exec(ctx, `SELECT count(*) FROM documents`)
			require.NoError(t, err, "the search of the old replica")
			require.NoError(t, search.Commit(ctx))
			require.NoError(t, <-migrated, "the start of the new server")
			requireRecordedMigrations(t, c)
		})
	}
}

// The first server waits in 057 and has committed 056. The second one waits for the
// first and continues after it, also when the login asks for another isolation level.
func TestTwoServersShareAnUpgrade(t *testing.T) {
	for name, stops := range map[string]bool{"both finish": false, "the first stops": true} {
		t.Run(name, func(t *testing.T) {
			address, ctx := startTestDatabase(t), t.Context()
			first := migrationTestClient(t, address)
			second := migrationTestClient(t, withFixtureOptions(t, address, "default_transaction_isolation=repeatable%20read"))
			applyMigrationPrefix(t, first, 55)
			reader, err := first.Pool.Begin(ctx)
			require.NoError(t, err)
			defer rollbackIngestTx(ctx, reader)
			_, err = reader.Exec(ctx, `SELECT count(*) FROM chunks`)
			require.NoError(t, err)

			firstCtx, stop := context.WithCancel(ctx)
			defer stop()
			firstDone, secondDone := make(chan error, 1), make(chan error, 1)
			go func() { firstDone <- first.RunMigrations(firstCtx) }()
			waitUntilBlocking(ctx, t, first, reader)
			require.Equal(t, 56, scanOne[int](ctx, t, first, `SELECT max(version) FROM schema_migrations`))
			go func() { secondDone <- second.RunMigrations(ctx) }()
			waitForAdvisoryKey(ctx, t, first, migrationLockID)
			if stops {
				stop()
				require.Error(t, <-firstDone)
			}
			require.NoError(t, reader.Commit(ctx))
			if !stops {
				require.NoError(t, <-firstDone)
			}
			require.NoError(t, <-secondDone)
			requireRecordedMigrations(t, first)
		})
	}
}

// Migration 057 changes documents first and then fails, because chunks has one of its
// columns already. It leaves nothing, and 055 and 056 stay complete and recorded.
func TestFailedUpgradeKeepsTheMigrationsBeforeIt(t *testing.T) {
	c, ctx := migrationTestClient(t, startTestDatabase(t)), t.Context()
	applyMigrationPrefix(t, c, 54)
	grantExec(t, c, `ALTER TABLE chunks ADD COLUMN table_row_last INTEGER`)
	require.ErrorContains(t, c.RunMigrations(ctx), "apply migration 057: ")
	const history = `SELECT string_agg(version||' '||applied_at,',' ORDER BY version) FROM schema_migrations WHERE version<57`
	finished := scanOne[string](ctx, t, c, history)
	require.Equal(t, 56, scanOne[int](ctx, t, c, `SELECT max(version) FROM schema_migrations`))
	require.Equal(t, "extraction_version", scanOne[string](ctx, t, c, `SELECT string_agg(column_name,',') FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name IN ('documents','chunks') AND column_name IN ('extraction_version','table_rows','table_row_first')`))
	require.True(t, scanOne[bool](ctx, t, c, `SELECT to_regclass('idx_documents_fingerprint') IS NOT NULL`))

	grantExec(t, c, `ALTER TABLE chunks DROP COLUMN table_row_last`)
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)
	require.Equal(t, finished, scanOne[string](ctx, t, c, history), "a finished migration ran again")
}
