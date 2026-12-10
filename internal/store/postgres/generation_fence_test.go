package postgres

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type activationValueKey struct{}

type activationRollbackTx struct {
	pgx.Tx
	rollback func(context.Context) error
}

func (tx activationRollbackTx) Rollback(ctx context.Context) error {
	return tx.rollback(ctx)
}

func TestActivationRollbackUsesIndependentContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "confirmed rollback"},
		{name: "closed transaction", err: fmt.Errorf("already ended: %w", pgx.ErrTxClosed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithDeadline(
				context.WithValue(t.Context(), activationValueKey{}, "activation"),
				time.Now().Add(-time.Second),
			)
			defer cancel()
			require.ErrorIs(t, parent.Err(), context.DeadlineExceeded)
			var cleanup context.Context
			tx := activationRollbackTx{rollback: func(ctx context.Context) error {
				require.Nil(t, cleanup, "rollback called twice")
				cleanup = ctx
				require.NoError(t, ctx.Err())
				require.Equal(t, "activation", ctx.Value(activationValueKey{}))
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.WithinDuration(t, time.Now().Add(3*time.Second), deadline, 100*time.Millisecond)
				return tc.err
			}}
			// An acknowledged rollback or ended transaction needs no transport.
			(&GenerationFence{}).rollbackActivation(parent, tx)
			require.NotNil(t, cleanup)
			require.ErrorIs(t, cleanup.Err(), context.Canceled)
		})
	}
}

type countingCloseConn struct {
	net.Conn
	closes atomic.Int32
}

func (c *countingCloseConn) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

func TestDiscardTransportAfterCleanup(t *testing.T) {
	dsn := startTestDatabase(t)
	client, err := NewClient(t.Context(), dsn, func(cfg *pgxpool.Config) {
		dial := cfg.ConnConfig.DialFunc
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, dialErr := dial(ctx, network, address)
			if dialErr != nil {
				return nil, dialErr
			}
			return &countingCloseConn{Conn: conn}, nil
		}
	})
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)

	ctx := t.Context()
	fence, err := client.FenceGeneration(ctx, "g2")
	require.NoError(t, err)
	t.Cleanup(func() { fence.Close(context.WithoutCancel(ctx)) })

	transport := fence.conn.PgConn().Conn()
	if secure, ok := transport.(*tls.Conn); ok {
		transport = secure.NetConn()
	}
	counted, ok := transport.(*countingCloseConn)
	require.True(t, ok)
	require.Zero(t, counted.closes.Load())

	require.NoError(t, fence.conn.Close(ctx))
	<-fence.conn.PgConn().CleanupDone()
	before := counted.closes.Load()
	require.Greater(t, before, int32(0))

	discardTransport(fence.conn)
	require.Equal(t, before, counted.closes.Load())
}
