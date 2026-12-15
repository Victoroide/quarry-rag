package postgres

import (
	"context"
	"crypto/tls"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// assertPooledSessionEnds runs call on a new pooled connection whose response
// to faultSQL is lost after PostgreSQL executed it, while pgx's own cleanup is
// parked. The pool must close the socket within a second of call returning,
// the backend must exit, and verify must then take the lock.
func assertPooledSessionEnds(t *testing.T, dsn string, secure *tls.Config, faultSQL string,
	call func(ctx context.Context, client *Client) error,
	held func(ctx context.Context, owner *Client, pid uint32) bool,
	verify func(ctx context.Context, t *testing.T, owner *Client)) {
	t.Helper()
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	socket, trace := activationFaultFixture(t, faultSQL, activationLoseRead)
	var optionRan, optionSawClosedSocket atomic.Bool
	client := activationFaultClient(t, dsn, trace, secure, func(cfg *pgxpool.Config) {
		// Send the faulted statement in one round-trip so the fault drops the
		// response after PostgreSQL executes it and takes its lock.
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		// An option's own BeforeClose runs after the client closes the lost socket.
		cfg.BeforeClose = func(conn *pgx.Conn) {
			if conn != trace.faultConn.Load() {
				return
			}
			select {
			case <-socket.closed:
				optionSawClosedSocket.Store(true)
			default:
			}
			optionRan.Store(true)
		}
	})
	// Occupy the warm pooled connection so call dials a new session, which
	// attaches the fault socket.
	warm, err := client.Pool.Acquire(ctx)
	require.NoError(t, err)
	t.Cleanup(warm.Release)

	var callErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		callErr = call(context.WithValue(ctx, activationSocketKey{}, socket), client)
	}()
	t.Cleanup(func() {
		socket.stopWatchdog()
		_ = socket.Close()
		<-done
		if faulted := trace.faultConn.Load(); faulted != nil && faulted.IsClosed() {
			<-faulted.PgConn().CleanupDone()
		}
	})

	started := awaitActivationSocket(t, socket)
	conn := trace.faultConn.Load()
	require.NotNil(t, conn)
	pid := conn.PgConn().PID()
	if secure != nil {
		assertTLSTransportSocket(t, conn, socket)
	}

	observerCtx, cancelObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer cancelObserver()
	require.Eventually(t, func() bool {
		return held(observerCtx, owner, pid)
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond)

	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "pooled call")
	returned := time.Now()
	require.Error(t, callErr)
	require.True(t, conn.IsClosed())

	timer := time.NewTimer(time.Until(returned.Add(time.Second)))
	defer timer.Stop()
	select {
	case <-socket.closed:
	case <-timer.C:
		t.Fatal("pooled connection socket was not closed within one second after call returned")
	}
	require.Eventually(t, optionRan.Load, time.Second, 10*time.Millisecond)
	require.True(t, optionSawClosedSocket.Load(), "option BeforeClose ran before the client closed the lost socket")
	require.True(t, trace.parkCancel.Load(), "pgx cancel dial must still be parked when the pool closes the socket")
	select {
	case <-socket.watchdog:
		t.Fatal("watchdog elapsed before the pool closed the lost socket")
	default:
	}
	if secure != nil {
		require.Zero(t, socket.laterWrites.Load(), "TLS disposal wrote to the underlying transport")
	}

	awaitActivationBackendExit(t, owner, pid, returned.Add(2*time.Second))
	verifyCtx, cancelVerify := context.WithDeadline(ctx, returned.Add(2*time.Second))
	defer cancelVerify()
	verify(verifyCtx, t, owner)
	socket.stopWatchdog()
}

func TestPooledTransactionEndsLostRowLockSession(t *testing.T) {
	const lockSQL = `SELECT singleton FROM vector_state WHERE singleton FOR UPDATE`
	for _, useTLS := range []bool{false, true} {
		name := "tcp"
		if useTLS {
			name = "tls"
		}
		t.Run(name, func(t *testing.T) {
			var (
				dsn    string
				secure *tls.Config
			)
			if useTLS {
				dsn, secure = activationTLSDatabase(t)
			} else {
				parallelDatabaseTest(t)
				dsn = startTestDatabase(t)
			}
			assertPooledSessionEnds(t, dsn, secure, lockSQL,
				func(ctx context.Context, client *Client) error {
					tx, err := client.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
					if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout=0`); err != nil {
						return err
					}
					var singleton bool
					return tx.QueryRow(ctx, lockSQL).Scan(&singleton)
				},
				func(ctx context.Context, owner *Client, pid uint32) bool {
					var locked bool
					err := owner.Pool.QueryRow(ctx, `SELECT state='idle in transaction' AND backend_xid IS NOT NULL
						FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&locked)
					return err == nil && locked
				},
				func(ctx context.Context, t *testing.T, owner *Client) {
					tx, err := owner.Pool.Begin(ctx)
					require.NoError(t, err)
					defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
					var singleton bool
					require.NoError(t, tx.QueryRow(ctx, `SELECT singleton FROM vector_state WHERE singleton FOR UPDATE NOWAIT`).Scan(&singleton))
					require.True(t, singleton)
				})
		})
	}
}

func TestFreezeWritersEndsLostAdmissionLockSession(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)

	assertPooledSessionEnds(t, dsn, nil, `SELECT pg_advisory_xact_lock($1)`,
		func(ctx context.Context, client *Client) error {
			return client.FreezeWriters(ctx, "g1")
		},
		func(ctx context.Context, owner *Client, pid uint32) bool {
			var count int
			err := owner.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
				WHERE pid=$1 AND locktype='advisory' AND granted
				AND classid::bigint=$2 AND objid::bigint=$3 AND objsubid=1`,
				pid, (ingestAdmissionLock>>32)&0xffffffff, ingestAdmissionLock&0xffffffff).Scan(&count)
			return err == nil && count == 1
		},
		func(ctx context.Context, t *testing.T, owner *Client) {
			tx, err := owner.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			var free bool
			require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, ingestAdmissionLock).Scan(&free))
			require.True(t, free)
			require.NoError(t, tx.Rollback(context.WithoutCancel(ctx)))
			require.NoError(t, owner.FreezeWriters(ctx, "g1"))
		})
}

func TestPooledHealthyDestroyStaysGraceful(t *testing.T) {
	t.Run("pool close", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		owner := dedicatedTestDatabase(t, dsn)
		ctx := t.Context()

		client, counted := countingDedicatedClient(t, dsn, nil)
		gracefulCloses := gracefulCloseCalls(t, client, counted)

		warm, err := client.Pool.Acquire(ctx)
		require.NoError(t, err)
		counted.Store(nil)

		conn, err := client.Pool.Acquire(context.WithValue(ctx, countedDialKey{}, struct{}{}))
		require.NoError(t, err)
		wrapped := counted.Load()
		require.NotNil(t, wrapped)
		require.Zero(t, wrapped.closes.Load())
		pid := conn.Conn().PgConn().PID()

		conn.Release()
		warm.Release()
		client.Pool.Close()

		require.Equal(t, gracefulCloses, wrapped.closes.Load(), "healthy pool close must close the transport exactly as one graceful pgx close does")
		awaitActivationBackendExit(t, owner, pid, time.Now().Add(5*time.Second))
	})

	t.Run("open transaction", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		owner := dedicatedTestDatabase(t, dsn)
		ctx := t.Context()

		client, counted := countingDedicatedClient(t, dsn, nil)
		gracefulCloses := gracefulCloseCalls(t, client, counted)

		warm, err := client.Pool.Acquire(ctx)
		require.NoError(t, err)
		t.Cleanup(warm.Release)
		counted.Store(nil)

		conn, err := client.Pool.Acquire(context.WithValue(ctx, countedDialKey{}, struct{}{}))
		require.NoError(t, err)
		wrapped := counted.Load()
		require.NotNil(t, wrapped)
		require.Zero(t, wrapped.closes.Load())
		rawConn := conn.Conn()
		pid := rawConn.PgConn().PID()
		cleanupDone := rawConn.PgConn().CleanupDone()

		_, err = conn.Exec(ctx, `BEGIN`)
		require.NoError(t, err)
		conn.Release()

		require.Eventually(t, func() bool {
			select {
			case <-cleanupDone:
				return wrapped.closes.Load() >= gracefulCloses
			default:
				return false
			}
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, gracefulCloses, wrapped.closes.Load(), "destroying a healthy connection with an open transaction must stay graceful")
		awaitActivationBackendExit(t, owner, pid, time.Now().Add(5*time.Second))
		require.Equal(t, gracefulCloses, wrapped.closes.Load())
	})
}
