package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestRequireCurrentSchemaReturnsReadFailure(t *testing.T) {
	isolatePostgresEnv(t)
	fake := newConnectFake(t, probeThenFault(hookFatal))
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()

	pgConn, err := pgconn.Connect(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgConn.Close(context.WithoutCancel(t.Context())) })

	err = requireCurrentSchema("Secret Schema", nil)(ctx, pgConn)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "57P01", pgErr.Code)
}

func TestRequireCurrentSchemaReturnsCanceledRead(t *testing.T) {
	isolatePostgresEnv(t)
	reached := make(chan struct{}, 1)
	fake := newConnectFake(t, probeThenFaultNotify(hookSilent, reached))
	connectCtx, connectCancel := context.WithTimeout(t.Context(), connectDeadline)
	defer connectCancel()

	pgConn, err := pgconn.Connect(connectCtx, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgConn.Close(context.WithoutCancel(t.Context())) })

	hookCtx, hookCancel := context.WithTimeout(t.Context(), connectDeadline)
	defer hookCancel()
	go func() {
		select {
		case <-reached:
			hookCancel()
		case <-hookCtx.Done():
		}
	}()

	err = requireCurrentSchema("Secret Schema", nil)(hookCtx, pgConn)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrMetadataSchema)
}

func TestRequireCurrentSchemaRefusesMismatch(t *testing.T) {
	const want = "postgres: metadata schema binding refused: DATABASE_SCHEMA is not the first usable schema; check that it exists and that the login has USAGE on it"
	for _, tc := range []struct {
		name string
		mode int32
	}{
		{name: "different schema", mode: answerSchema},
		{name: "no usable schema", mode: answerNull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatePostgresEnv(t)
			server := startSchemaServer(t, "Other")
			server.mode.Store(tc.mode)
			ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
			defer cancel()

			pgConn, err := pgconn.Connect(ctx, server.dsn())
			require.NoError(t, err)
			t.Cleanup(func() { _ = pgConn.Close(context.WithoutCancel(t.Context())) })

			err = requireCurrentSchema("Secret Schema", nil)(ctx, pgConn)
			require.ErrorIs(t, err, ErrMetadataSchema)
			require.EqualError(t, err, want)
		})
	}
}

func TestPooledConnectHookReadFailureIsNotASchemaRefusal(t *testing.T) {
	isolatePostgresEnv(t)
	const schema = "Secret Schema"
	server := startSchemaServer(t, schema, utf8Session)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()

	client, err := NewClientWithSchema(ctx, server.dsn()+" default_query_exec_mode=exec", schema)
	require.NoError(t, err)
	defer client.Pool.Close()

	held, err := client.Pool.Acquire(ctx)
	require.NoError(t, err)
	defer held.Release()

	server.mode.Store(answerError)
	conn, err := client.Pool.Acquire(ctx)
	require.Nil(t, conn)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "57P01", pgErr.Code)
	require.ErrorIs(t, err, ErrConnect)
	require.EqualError(t, err, "postgres: connect: server error SQLSTATE 57P01")
}

func TestDedicatedConnectHookReadFailureIsNotASchemaRefusal(t *testing.T) {
	isolatePostgresEnv(t)
	const schema = "Secret Schema"
	server := startSchemaServer(t, schema, utf8Session)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()

	client, err := NewClientWithSchema(ctx, server.dsn()+" default_query_exec_mode=exec", schema)
	require.NoError(t, err)
	defer client.Pool.Close()

	server.mode.Store(answerError)
	conn, err := pgx.ConnectConfig(ctx, client.Pool.Config().ConnConfig)
	require.Nil(t, conn)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "57P01", pgErr.Code)
}
