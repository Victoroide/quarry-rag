package postgres

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const livenessPingIdleWait = 1200 * time.Millisecond

// waitIdle sleeps for d on one timer so an idle pooled connection crosses
// pgxpool's one-second liveness ping threshold without polling.
func waitIdle(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatalf("context ended while waiting for idle connection: %v", t.Context().Err())
	}
}

func TestBoundPoolSkipsLivenessPing(t *testing.T) {
	isolatePostgresEnv(t)
	ctx := t.Context()
	server := startSchemaServer(t, "Bound Corpus", utf8Session)
	tracer := &metadataStatementTracer{}
	client, err := NewClientWithSchema(ctx, server.dsn()+" default_query_exec_mode=exec", "Bound Corpus", WithQueryTracer(tracer))
	require.NoError(t, err)
	defer client.Pool.Close()

	shouldPing := client.Pool.Config().ShouldPing
	require.NotNil(t, shouldPing)
	require.False(t, shouldPing(ctx, pgxpool.ShouldPingParams{IdleDuration: time.Hour}))

	openedBefore := server.opened.Load()
	pingsBefore := server.pings.Load()
	syncsBefore := server.syncs.Load()
	tracedBefore := len(tracer.snapshot())

	conn, err := client.Pool.Acquire(ctx)
	require.NoError(t, err)
	conn.Release()

	require.Equal(t, openedBefore, server.opened.Load(), "the pool reuses its warm connection")
	require.Equal(t, pingsBefore, server.pings.Load(), "acquisition sends no liveness ping")
	require.Equal(t, syncsBefore+1, server.syncs.Load(), "acquisition runs exactly one schema check")
	require.Equal(t, []string{currentSchemaQuery}, tracer.snapshot()[tracedBefore:])

	waitIdle(t, livenessPingIdleWait)

	conn, err = client.Pool.Acquire(ctx)
	require.NoError(t, err)
	conn.Release()

	require.Equal(t, openedBefore, server.opened.Load(), "the idle connection is reused")
	require.Equal(t, pingsBefore, server.pings.Load(), "idle acquisition sends no liveness ping")
	require.Equal(t, syncsBefore+2, server.syncs.Load(), "idle acquisition runs exactly one schema check")
	require.Equal(t, []string{currentSchemaQuery, currentSchemaQuery}, tracer.snapshot()[tracedBefore:])
}

func TestBoundPoolKeepsOptionShouldPing(t *testing.T) {
	isolatePostgresEnv(t)
	ctx := t.Context()
	server := startSchemaServer(t, "Bound Corpus", utf8Session)
	var optionCalls atomic.Int32
	client, err := NewClientWithSchema(ctx, server.dsn()+" default_query_exec_mode=exec", "Bound Corpus", func(cfg *pgxpool.Config) {
		cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool {
			optionCalls.Add(1)
			return true
		}
	})
	require.NoError(t, err)
	defer client.Pool.Close()

	openedBefore := server.opened.Load()
	for range 2 {
		callsBefore := optionCalls.Load()
		pingsBefore := server.pings.Load()
		syncsBefore := server.syncs.Load()

		conn, acquireErr := client.Pool.Acquire(ctx)
		require.NoError(t, acquireErr)
		conn.Release()

		require.Equal(t, openedBefore, server.opened.Load(), "the pool reuses its warm connection")
		require.Equal(t, callsBefore+1, optionCalls.Load(), "option ShouldPing runs on each acquisition")
		require.Equal(t, pingsBefore+1, server.pings.Load(), "option ShouldPing sends one liveness ping")
		require.Equal(t, syncsBefore+1, server.syncs.Load(), "the pooled schema check still runs once")
	}
}

func TestBoundPoolKeepsPingWithPingTimeout(t *testing.T) {
	isolatePostgresEnv(t)
	ctx := t.Context()
	server := startSchemaServer(t, "Bound Corpus", utf8Session)
	dsn := server.dsn() + " default_query_exec_mode=exec pool_ping_timeout=5s"
	client, err := NewClientWithSchema(ctx, dsn, "Bound Corpus")
	require.NoError(t, err)
	defer client.Pool.Close()

	require.Nil(t, client.Pool.Config().ShouldPing)
	require.Equal(t, 5*time.Second, client.Pool.Config().PingTimeout)

	// Acquire and release once so the idle interval begins from a known point.
	conn, err := client.Pool.Acquire(ctx)
	require.NoError(t, err)
	conn.Release()

	openedBefore := server.opened.Load()
	pingsBefore := server.pings.Load()
	syncsBefore := server.syncs.Load()

	waitIdle(t, livenessPingIdleWait)

	conn, err = client.Pool.Acquire(ctx)
	require.NoError(t, err)
	conn.Release()

	require.Equal(t, openedBefore, server.opened.Load(), "the idle connection is reused")
	require.Equal(t, pingsBefore+1, server.pings.Load(), "pool_ping_timeout keeps pgxpool's liveness ping")
	require.Equal(t, syncsBefore+1, server.syncs.Load(), "the pooled schema check still runs once")
}

func TestUnboundPoolKeepsDefaultPing(t *testing.T) {
	isolatePostgresEnv(t)
	ctx := t.Context()
	server := startSchemaServer(t, "Bound Corpus", utf8Session)
	client, err := NewClient(ctx, server.dsn()+" default_query_exec_mode=exec")
	require.NoError(t, err)
	defer client.Pool.Close()

	require.Nil(t, client.Pool.Config().ShouldPing)

	// Acquire and release once so the idle interval begins from a known point.
	conn, err := client.Pool.Acquire(ctx)
	require.NoError(t, err)
	conn.Release()

	openedBefore := server.opened.Load()
	pingsBefore := server.pings.Load()
	syncsBefore := server.syncs.Load()

	waitIdle(t, livenessPingIdleWait)

	conn, err = client.Pool.Acquire(ctx)
	require.NoError(t, err)
	conn.Release()

	require.Equal(t, openedBefore, server.opened.Load(), "the idle connection is reused")
	require.Equal(t, pingsBefore+1, server.pings.Load(), "unset mode keeps pgxpool's default liveness ping")
	require.Equal(t, syncsBefore, server.syncs.Load(), "unset mode runs no pooled schema check")
}
