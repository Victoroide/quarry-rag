package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// prepare runs the statements that fill a database for a test on a connection of its own,
// which has no statement_timeout. The connections of the store end a statement after
// 30 seconds, as they should, and a slow machine needs longer to insert a few hundred
// thousand chunks or to build an index over them. The searches that a test checks
// keep that limit, because they run on the connections of the store.
func prepare(t *testing.T, c *Client, statements ...string) {
	t.Helper()
	config := c.Pool.Config().ConnConfig
	config.RuntimeParams["statement_timeout"] = "0"
	conn, err := pgx.ConnectConfig(t.Context(), config)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) }()
	for _, statement := range statements {
		_, err = conn.Exec(t.Context(), statement)
		require.NoError(t, err)
	}
}
