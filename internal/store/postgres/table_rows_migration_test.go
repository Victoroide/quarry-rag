package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The server of the release before searches and writes while this migration waits. Both hold one
// of the tables and then need the other, and neither of them nor the migration may fail.
func TestMigrationOfTableRowsLetsOthersFinish(t *testing.T) {
	for _, tables := range [][2]string{{"chunks", "documents"}, {"documents", "chunks"}} {
		t.Run(tables[0]+" first", func(t *testing.T) {
			c, _, _ := recutDatabase(t)
			ctx := t.Context()
			grantExec(t, c, `ALTER TABLE documents DROP COLUMN table_rows`)
			grantExec(t, c, `ALTER TABLE chunks DROP COLUMN table_row_first, DROP COLUMN table_row_last`)
			grantExec(t, c, `DELETE FROM schema_migrations WHERE version=57`)
			tx, err := c.Pool.Begin(ctx)
			require.NoError(t, err)
			defer rollbackIngestTx(ctx, tx)
			_, err = tx.Exec(ctx, `SELECT count(*) FROM `+tables[0])
			require.NoError(t, err)
			migrated := make(chan error, 1)
			go func() { migrated <- c.RunMigrations(ctx) }()
			require.Eventually(t, func() bool {
				var waits bool
				scanErr := c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::int=ANY(pg_blocking_pids(pid)))`, tx.Conn().PgConn().PID()).Scan(&waits)
				return scanErr == nil && waits
			}, 10*time.Second, 5*time.Millisecond)
			_, err = tx.Exec(ctx, `SELECT count(*) FROM `+tables[1])
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			require.NoError(t, <-migrated)
			require.Nil(t, scanOne[*int](ctx, t, c, `SELECT max(table_rows) FROM documents`))
			require.Equal(t, 1, scanOne[int](ctx, t, c, `SELECT count(*) FROM schema_migrations WHERE version=57`))
		})
	}
}

func scanOne[T any](ctx context.Context, t *testing.T, c *Client, query string) (value T) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(ctx, query).Scan(&value))
	return value
}
