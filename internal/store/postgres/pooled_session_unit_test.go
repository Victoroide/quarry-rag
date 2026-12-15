package postgres

import (
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestEndLostPooledSessionRunsNext(t *testing.T) {
	t.Run("runs next", func(t *testing.T) {
		var (
			calls int
			got   *pgx.Conn
		)
		hook := endLostPooledSession(func(conn *pgx.Conn) {
			calls++
			got = conn
		})
		hook(nil)
		require.Equal(t, 1, calls)
		require.Nil(t, got)
	})

	t.Run("nil next", func(t *testing.T) {
		require.NotPanics(t, func() {
			endLostPooledSession(nil)(nil)
		})
	})
}

func TestNewClientKeepsOptionBeforeClose(t *testing.T) {
	isolatePostgresEnv(t)
	server := startSchemaServer(t, "public", sessionParam{name: "client_encoding", value: "UTF8"})

	var (
		calls atomic.Int32
		seen  atomic.Pointer[pgx.Conn]
	)
	client, err := NewClient(t.Context(), server.dsn(), func(cfg *pgxpool.Config) {
		cfg.BeforeClose = func(conn *pgx.Conn) {
			seen.Store(conn)
			calls.Add(1)
		}
	})
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)

	hook := client.Pool.Config().BeforeClose
	require.NotNil(t, hook)

	conn := server.connect(t)
	hook(conn)
	require.Equal(t, int32(1), calls.Load())
	require.Same(t, conn, seen.Load())
	require.False(t, conn.IsClosed())
}

func TestNewClientInstallsBeforeCloseWithoutOptions(t *testing.T) {
	isolatePostgresEnv(t)
	server := startSchemaServer(t, "public", sessionParam{name: "client_encoding", value: "UTF8"})

	client, err := NewClient(t.Context(), server.dsn())
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)

	require.NotNil(t, client.Pool.Config().BeforeClose)
}

func TestNewClientWithSchemaInstallsAndChainsBeforeClose(t *testing.T) {
	t.Run("without options", func(t *testing.T) {
		isolatePostgresEnv(t)
		const schema = "Bound Corpus"
		server := startSchemaServer(t, schema, sessionParam{name: "client_encoding", value: "UTF8"})

		client, err := NewClientWithSchema(t.Context(), server.dsn()+" default_query_exec_mode=exec", schema)
		require.NoError(t, err)
		t.Cleanup(client.Pool.Close)

		require.NotNil(t, client.Pool.Config().BeforeClose)
	})

	t.Run("with option", func(t *testing.T) {
		isolatePostgresEnv(t)
		const schema = "Bound Corpus"
		server := startSchemaServer(t, schema, sessionParam{name: "client_encoding", value: "UTF8"})

		var (
			calls atomic.Int32
			seen  atomic.Pointer[pgx.Conn]
		)
		client, err := NewClientWithSchema(t.Context(), server.dsn()+" default_query_exec_mode=exec", schema, func(cfg *pgxpool.Config) {
			cfg.BeforeClose = func(conn *pgx.Conn) {
				seen.Store(conn)
				calls.Add(1)
			}
		})
		require.NoError(t, err)
		t.Cleanup(client.Pool.Close)

		hook := client.Pool.Config().BeforeClose
		require.NotNil(t, hook)

		conn := server.connect(t)
		hook(conn)
		require.Equal(t, int32(1), calls.Load())
		require.Same(t, conn, seen.Load())
		require.False(t, conn.IsClosed())
	})
}
