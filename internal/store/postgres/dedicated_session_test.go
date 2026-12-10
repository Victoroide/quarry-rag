package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type countedDialKey struct{}

func dedicatedTestDatabase(t *testing.T, dsn string) *Client {
	t.Helper()
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))
	return owner
}

func assertDedicatedSocketClosed(t *testing.T, socket *activationSocket) {
	t.Helper()
	select {
	case <-socket.closed:
	default:
		t.Fatal("release path returned before closing the transport")
	}
}

func awaitDedicatedDone(t *testing.T, done <-chan struct{}, deadline time.Time, label string) {
	t.Helper()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("%s did not return before the deadline", label)
	}
}

func assertTLSTransportSocket(t *testing.T, conn *pgx.Conn, socket *activationSocket) {
	t.Helper()
	transport, ok := conn.PgConn().Conn().(*tls.Conn)
	require.True(t, ok)
	require.Same(t, socket, transport.NetConn())
	require.NotEmpty(t, transport.ConnectionState().VerifiedChains)
}

func countingDedicatedClient(t *testing.T, dsn string, trace *activationTrace) (*Client, *atomic.Pointer[countingCloseConn]) {
	t.Helper()
	counted := &atomic.Pointer[countingCloseConn]{}
	client, err := NewClient(t.Context(), dsn, func(cfg *pgxpool.Config) {
		if trace != nil {
			cfg.ConnConfig.Tracer = trace
		}
		dial := cfg.ConnConfig.DialFunc
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, dialErr := dial(ctx, network, address)
			if dialErr != nil {
				return nil, dialErr
			}
			if _, ok := ctx.Value(countedDialKey{}).(struct{}); ok {
				wrapped := &countingCloseConn{Conn: conn}
				counted.Store(wrapped)
				return wrapped, nil
			}
			return conn, nil
		}
	})
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	return client, counted
}

// gracefulCloseCalls reports how many times pgx closes the transport during
// one graceful Close of a healthy connection. pgx closes it in a deferred call
// and again on return, so the count is a property of the driver. Release-path
// tests compare against it to prove the code under test adds no close of its
// own.
func gracefulCloseCalls(t *testing.T, client *Client, counted *atomic.Pointer[countingCloseConn]) int32 {
	t.Helper()
	ctx := t.Context()
	conn, err := pgx.ConnectConfig(context.WithValue(ctx, countedDialKey{}, struct{}{}), client.Pool.Config().ConnConfig)
	require.NoError(t, err)
	wrapped := counted.Load()
	require.NotNil(t, wrapped)
	require.Zero(t, wrapped.closes.Load())
	require.NoError(t, conn.Close(ctx))
	<-conn.PgConn().CleanupDone()
	calls := wrapped.closes.Load()
	require.Positive(t, calls)
	return calls
}

func TestWriterSessionReleaseDiscardsLostSession(t *testing.T) {
	tests := []struct {
		name         string
		tls          bool
		cancelParent bool
	}{
		{name: "tcp"},
		{name: "tls", tls: true},
		{name: "canceled parent", cancelParent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			var (
				dsn    string
				secure *tls.Config
			)
			if tc.tls {
				dsn, secure = activationTLSDatabase(t)
			} else {
				dsn = startTestDatabase(t)
			}
			owner := dedicatedTestDatabase(t, dsn)
			ctx := t.Context()

			socket, trace := activationFaultFixture(t, "rollback", activationLoseRead)
			client := activationFaultClient(t, dsn, trace, secure)

			acquireCtx := context.WithValue(ctx, activationSocketKey{}, socket)
			var cancelAcquire context.CancelFunc
			if tc.cancelParent {
				acquireCtx, cancelAcquire = context.WithCancel(acquireCtx)
				defer cancelAcquire()
			}
			release, err := client.AcquireWriter(acquireCtx)
			require.NoError(t, err)
			if cancelAcquire != nil {
				cancelAcquire()
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				release()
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
			if tc.tls {
				assertTLSTransportSocket(t, conn, socket)
			}

			close(socket.releaseRead)
			awaitDedicatedDone(t, done, started.Add(5*time.Second), "writer release")
			require.True(t, conn.IsClosed())
			assertDedicatedSocketClosed(t, socket)
			if tc.tls {
				require.Zero(t, socket.laterWrites.Load(), "TLS disposal wrote to the underlying transport")
			}
			if tc.cancelParent {
				require.NoError(t, trace.query(t, "rollback").entryErr)
			}
			require.Empty(t, client.writerSlots)

			awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
			freezeCtx, cancelFreeze := context.WithDeadline(ctx, started.Add(6*time.Second))
			defer cancelFreeze()
			require.NoError(t, owner.FreezeWriters(freezeCtx, activationTarget))
			require.NoError(t, owner.ThawWriters(ctx))
			socket.stopWatchdog()
		})
	}
}

func TestWriterSessionAcquireDiscardsLostGate(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	const gateSQL = `SELECT active, frozen, profile_hash FROM vector_writer_state()`
	socket, trace := activationFaultFixture(t, gateSQL, activationLoseRead)
	client := activationFaultClient(t, dsn, trace, nil, func(cfg *pgxpool.Config) {
		// Send the gate query in one round-trip so the fault drops the
		// response after PostgreSQL takes FOR SHARE OF vector_state.
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	})

	var (
		release    func()
		acquireErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		release, acquireErr = client.AcquireWriter(context.WithValue(ctx, activationSocketKey{}, socket))
	}()
	t.Cleanup(func() {
		socket.stopWatchdog()
		_ = socket.Close()
		<-done
		if release != nil {
			release()
		}
		if faulted := trace.faultConn.Load(); faulted != nil && faulted.IsClosed() {
			<-faulted.PgConn().CleanupDone()
		}
	})

	started := awaitActivationSocket(t, socket)
	conn := trace.faultConn.Load()
	require.NotNil(t, conn)
	pid := conn.PgConn().PID()

	observerCtx, cancelObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer cancelObserver()
	require.Eventually(t, func() bool {
		var sentinel int
		lockErr := owner.Pool.QueryRow(observerCtx, `SELECT 1 FROM vector_state WHERE singleton FOR UPDATE NOWAIT`).Scan(&sentinel)
		var pgErr *pgconn.PgError
		return errors.As(lockErr, &pgErr) && pgErr.Code == "55P03"
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond)

	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "AcquireWriter")
	require.Error(t, acquireErr)
	require.Nil(t, release)
	require.True(t, conn.IsClosed())
	assertDedicatedSocketClosed(t, socket)
	require.Empty(t, client.writerSlots)

	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	freezeCtx, cancelFreeze := context.WithDeadline(ctx, started.Add(6*time.Second))
	defer cancelFreeze()
	require.NoError(t, owner.FreezeWriters(freezeCtx, activationTarget))
	require.NoError(t, owner.ThawWriters(ctx))
	socket.stopWatchdog()
}

func TestRunWriterOperationDiscardsLostGuard(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	socket, trace := activationFaultFixture(t, "rollback", activationLoseRead)
	client := activationFaultClient(t, dsn, trace, nil)

	var opErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		opErr = client.RunWriterOperation(
			context.WithValue(ctx, activationSocketKey{}, socket),
			domain.WriterOperationHeldRelease,
			"target",
			func(context.Context) error { return nil },
		)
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

	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "RunWriterOperation")
	require.NoError(t, opErr)
	require.True(t, conn.IsClosed())
	assertDedicatedSocketClosed(t, socket)
	require.Empty(t, client.writerSlots)

	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	freezeCtx, cancelFreeze := context.WithDeadline(ctx, started.Add(6*time.Second))
	defer cancelFreeze()
	require.NoError(t, owner.FreezeWriters(freezeCtx, activationTarget))
	require.NoError(t, owner.ThawWriters(ctx))
	socket.stopWatchdog()
}

func TestWriterSessionHealthyReleaseIsGraceful(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	var sessionConn atomic.Pointer[pgx.Conn]
	trace := &activationTrace{
		onQueryStart: func(_ context.Context, conn *pgx.Conn, sql string) {
			if sql == "rollback" {
				sessionConn.Store(conn)
			}
		},
	}
	client, counted := countingDedicatedClient(t, dsn, trace)
	gracefulCloses := gracefulCloseCalls(t, client, counted)

	release, err := client.AcquireWriter(context.WithValue(ctx, countedDialKey{}, struct{}{}))
	require.NoError(t, err)
	release()

	conn := sessionConn.Load()
	require.NotNil(t, conn)
	require.Equal(t, []string{"begin", "rollback"}, trace.controls())
	require.True(t, conn.IsClosed())
	select {
	case <-conn.PgConn().CleanupDone():
	default:
		t.Fatal("healthy writer close did not finish cleanup synchronously")
	}
	wrapped := counted.Load()
	require.NotNil(t, wrapped)
	require.Equal(t, gracefulCloses, wrapped.closes.Load(), "healthy release must close the transport exactly as one graceful pgx close does")
	require.Empty(t, client.writerSlots)
	awaitActivationBackendExit(t, owner, conn.PgConn().PID(), time.Now().Add(5*time.Second))
}

func TestLegacyDeletionDiscardsLostLockResponse(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	// Closing the client's own socket requires no database privilege; run under
	// a restricted role rather than the schema owner.
	_, role := provisionReindexRole(t, owner)
	grants := readPublishedReindexGrantBlocks(t)
	grantExec(t, owner, replaceReindexRole(grants.base, role, ""))

	const lockSQL = `SELECT pg_advisory_lock_shared($1)`
	socket, trace := activationFaultFixture(t, lockSQL, activationLoseRead)
	client := activationFaultClient(t, dsn, trace, nil, func(cfg *pgxpool.Config) {
		cfg.ConnConfig.User = role
		cfg.ConnConfig.Password = "fixture-password"
		// Send the lock statement in one round-trip so the fault drops the
		// response after PostgreSQL grants the shared advisory lock.
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	})
	client.SetLegacyDeletionConcurrency(1)

	var (
		removed   atomic.Bool
		legacyErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		legacyErr = client.WithLegacyDeletion(
			context.WithValue(ctx, activationSocketKey{}, socket),
			domain.DocumentID(uuid.NewString()),
			func(domain.LegacyDocumentStore) error {
				removed.Store(true)
				return nil
			},
		)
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

	observerCtx, cancelObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer cancelObserver()
	require.Eventually(t, func() bool {
		var count int
		lockErr := owner.Pool.QueryRow(observerCtx, `SELECT count(*) FROM pg_locks
			WHERE pid=$1 AND locktype='advisory' AND granted AND mode='ShareLock'
			AND classid::bigint=$2 AND objid::bigint=$3 AND objsubid=1`,
			pid, (DeletionActivationLockID>>32)&0xffffffff, DeletionActivationLockID&0xffffffff).Scan(&count)
		return lockErr == nil && count == 1
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond)

	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "WithLegacyDeletion")
	require.Error(t, legacyErr)
	require.ErrorIs(t, legacyErr, pgconn.ErrConnClosed)
	require.False(t, removed.Load())
	require.True(t, conn.IsClosed())
	assertDedicatedSocketClosed(t, socket)

	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	activateCtx, cancelActivate := context.WithDeadline(ctx, started.Add(6*time.Second))
	defer cancelActivate()
	_, actErr := owner.ActivateDeletion(activateCtx)
	require.NoError(t, actErr)

	// Releasing pgx's cancel dial lets CleanupDone settle before re-enabling
	// normal dials for the slot-release check on the same client.
	socket.stopWatchdog()
	<-conn.PgConn().CleanupDone()
	trace.parkCancel.Store(false)

	secondErr := client.WithLegacyDeletion(ctx, domain.DocumentID(uuid.NewString()), func(domain.LegacyDocumentStore) error {
		removed.Store(true)
		return nil
	})
	require.ErrorIs(t, secondErr, domain.ErrDeletionActivated)
	require.NotErrorIs(t, secondErr, domain.ErrTooManyLegacyDeletions)
	require.False(t, removed.Load())
}

func TestLegacyDeletionLostSessionReleasesActivationLock(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		name := "tcp"
		if useTLS {
			name = "tls"
		}
		t.Run(name, func(t *testing.T) {
			parallelDatabaseTest(t)
			var (
				dsn    string
				secure *tls.Config
			)
			if useTLS {
				dsn, secure = activationTLSDatabase(t)
			} else {
				dsn = startTestDatabase(t)
			}
			owner := dedicatedTestDatabase(t, dsn)
			ctx := t.Context()

			socket, trace := activationFaultFixture(t, "SELECT 1", activationLoseRead)
			counted := &countingCloseConn{}
			socket.wrapConn = func(raw net.Conn) net.Conn {
				counted.Conn = raw
				return counted
			}
			client := activationFaultClient(t, dsn, trace, secure)
			// Keep a warm pooled connection so fallback on the pool does not
			// need to dial while parkCancel holds pgx's cancel dial.
			require.NoError(t, client.Pool.Ping(ctx))

			afterExec := make(chan error, 1)
			allowReturn := make(chan struct{})
			var (
				connNilAfterExec atomic.Bool
				legacyErr        error
			)
			faultCtx := context.WithValue(ctx, activationSocketKey{}, socket)
			done := make(chan struct{})
			go func() {
				defer close(done)
				legacyErr = client.WithLegacyDeletion(
					faultCtx,
					domain.DocumentID(uuid.NewString()),
					func(store domain.LegacyDocumentStore) error {
						l, ok := store.(*legacyDeletion)
						if !ok {
							return errors.New("unexpected legacy store type")
						}
						_, execErr := l.exec(faultCtx, "SELECT 1")
						connNilAfterExec.Store(l.conn == nil)
						afterExec <- execErr
						select {
						case <-allowReturn:
						case <-socket.watchdog:
						}
						return nil
					},
				)
			}()
			t.Cleanup(func() {
				select {
				case <-allowReturn:
				default:
					close(allowReturn)
				}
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
			if useTLS {
				assertTLSTransportSocket(t, conn, socket)
			}

			close(socket.releaseRead)
			execErr := activationResult(t, afterExec, started.Add(5*time.Second))
			require.NoError(t, execErr)
			require.True(t, connNilAfterExec.Load())
			require.True(t, conn.IsClosed())
			assertDedicatedSocketClosed(t, socket)
			require.Equal(t, int32(1), counted.closes.Load())
			if useTLS {
				require.Zero(t, socket.laterWrites.Load(), "TLS disposal wrote to the underlying transport")
			}

			awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
			activateCtx, cancelActivate := context.WithDeadline(ctx, started.Add(6*time.Second))
			defer cancelActivate()
			_, actErr := owner.ActivateDeletion(activateCtx)
			require.NoError(t, actErr)

			// Let remove return and verify deferred close does not double-close
			// or send an unlock on the discarded session.
			close(allowReturn)
			awaitDedicatedDone(t, done, started.Add(5*time.Second), "WithLegacyDeletion")
			require.NoError(t, legacyErr)
			require.Equal(t, int32(1), counted.closes.Load())
			require.Empty(t, trace.controls())
			if useTLS {
				require.Zero(t, socket.laterWrites.Load())
			}
			socket.stopWatchdog()
		})
	}
}

func TestLegacyDeletionHealthyCloseUnlocksFirst(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	var (
		sessionConn       atomic.Pointer[pgx.Conn]
		unlockCount       atomic.Int32
		unlockBeforeClose atomic.Bool
	)
	var counted *atomic.Pointer[countingCloseConn]
	trace := &activationTrace{
		onQueryStart: func(_ context.Context, conn *pgx.Conn, sql string) {
			if sql == `SELECT pg_advisory_unlock_all()` {
				sessionConn.Store(conn)
				unlockCount.Add(1)
				if wrapped := counted.Load(); wrapped != nil && wrapped.closes.Load() == 0 {
					unlockBeforeClose.Store(true)
				}
			}
		},
	}
	client, countedPtr := countingDedicatedClient(t, dsn, trace)
	counted = countedPtr
	gracefulCloses := gracefulCloseCalls(t, client, counted)

	id := fixtureShapedID()
	err := client.WithLegacyDeletion(context.WithValue(ctx, countedDialKey{}, struct{}{}), id, func(domain.LegacyDocumentStore) error {
		return nil
	})
	require.NoError(t, err)

	conn := sessionConn.Load()
	require.NotNil(t, conn)
	require.Equal(t, int32(1), unlockCount.Load())
	require.True(t, unlockBeforeClose.Load(), "pg_advisory_unlock_all must run before closing the transport")
	wrapped := counted.Load()
	require.NotNil(t, wrapped)
	require.Equal(t, gracefulCloses, wrapped.closes.Load(), "healthy close must close the transport exactly as one graceful pgx close does")
	select {
	case <-conn.PgConn().CleanupDone():
	default:
		t.Fatal("healthy legacy deletion close did not finish cleanup synchronously")
	}

	tx, err := owner.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var activationFree, fixtureFree bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, DeletionActivationLockID).Scan(&activationFree))
	require.True(t, activationFree)
	require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+fixtureDocumentLockKey+`)`, string(id)).Scan(&fixtureFree))
	require.True(t, fixtureFree)
	awaitActivationBackendExit(t, owner, conn.PgConn().PID(), time.Now().Add(5*time.Second))
}

func TestHeldReleaseClaimRetryEndsLostSession(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	id, incarnation, key := pendingHeldSource(t, owner)

	const finalizePrefix = "UPDATE document_deletions\n\t\tSET finalized=TRUE"
	const clearClaimPrefix = "UPDATE document_deletions SET claim=NULL,claim_until=NULL"
	socket, trace := activationFaultFixture(t, finalizePrefix, activationLoseRead)
	trace.faultPrefix = true
	client := activationFaultClient(t, dsn, trace, nil, func(cfg *pgxpool.Config) {
		// Send the finalization UPDATE in one round-trip so the fault drops
		// its response after PostgreSQL locks the receipt row.
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	})

	faultCtx := context.WithValue(ctx, activationSocketKey{}, socket)
	h, conn, closeGuard := dedicatedHeldClaimWithSocket(t, client, true, socket)
	oldPID := conn.PgConn().PID()

	var (
		retryStarted       atomic.Int64
		retrySawClosed     atomic.Bool
		retrySawOldPIDGone atomic.Bool
	)
	trace.onQueryStart = func(queryCtx context.Context, queryConn *pgx.Conn, sql string) {
		if strings.HasPrefix(sql, clearClaimPrefix) && queryConn.PgConn().PID() != oldPID {
			retryStarted.Store(time.Now().UnixNano())
			select {
			case <-socket.closed:
				retrySawClosed.Store(true)
			default:
			}
			checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(queryCtx), time.Second)
			defer cancelCheck()
			for {
				var exists bool
				queryErr := owner.Pool.QueryRow(checkCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid=$1)`, oldPID).Scan(&exists)
				if queryErr == nil && !exists {
					retrySawOldPIDGone.Store(true)
					break
				}
				if checkCtx.Err() != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}

	var (
		keys       []string
		releaseErr error
	)
	ops := heldSourceOps(t, &keys)
	done := make(chan struct{})
	go func() {
		defer close(done)
		releaseErr = h.release(faultCtx, id, incarnation, ops)
	}()
	t.Cleanup(func() {
		socket.stopWatchdog()
		_ = socket.Close()
		<-done
		if conn.IsClosed() {
			<-conn.PgConn().CleanupDone()
		}
		closeGuard()
	})

	started := awaitActivationSocket(t, socket)
	observerCtx, cancelObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer cancelObserver()
	require.Eventually(t, func() bool {
		var sentinel int
		lockErr := owner.Pool.QueryRow(observerCtx, `SELECT 1 FROM document_deletions WHERE document_id=$1 FOR UPDATE NOWAIT`, string(id)).Scan(&sentinel)
		var pgErr *pgconn.PgError
		return errors.As(lockErr, &pgErr) && pgErr.Code == "55P03"
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond)

	releasedAt := time.Now()
	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "held release")
	finishedAt := time.Now()

	require.ErrorIs(t, releaseErr, pgconn.ErrConnClosed)
	require.Equal(t, []string{key}, keys)
	require.True(t, conn.IsClosed())
	assertDedicatedSocketClosed(t, socket)
	require.NotZero(t, retryStarted.Load())
	require.True(t, retrySawClosed.Load(), "lost mutation session socket must close before retry UPDATE starts")
	require.True(t, retrySawOldPIDGone.Load(), "old backend must exit before retry UPDATE starts")
	require.Less(t, finishedAt.Sub(releasedAt), deletionClaimReleaseTimeout)

	row := snapshotHeldClaim(ctx, t, owner, id)
	require.Nil(t, row.claim)
	require.Nil(t, row.until)
	awaitActivationBackendExit(t, owner, oldPID, started.Add(6*time.Second))
	socket.stopWatchdog()
}

func TestReleaseHeldWithSessionDiscardsLostSession(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	doc := acceptDocument(t, owner, "legacy held release lost session", false, true)
	_, err := owner.Pool.Exec(ctx, `INSERT INTO document_deletions
		(document_id,incarnation,kind,vector_mode,vector_index,source_bucket,source_key,held)
		VALUES($1,$2,'legacy_reservation','legacy','retired-index','originals',$3,TRUE)`,
		string(doc.id), doc.incarnation, doc.key)
	require.NoError(t, err)
	_, err = owner.Pool.Exec(ctx, `DELETE FROM documents WHERE id=$1`, string(doc.id))
	require.NoError(t, err)

	socket, trace := activationFaultFixture(t, "commit", activationLoseRead)
	// Skip the writer guard dial so the fault socket attaches to the dedicated
	// mutation connection opened by releaseHeldWithSession.
	socket.skipDials.Store(1)
	client := activationFaultClient(t, dsn, trace, nil)

	var (
		sourceCalled atomic.Bool
		releaseErr   error
	)
	ops := domain.DeleteOperations{
		VectorIndex:  "retired-index",
		SourceBucket: "originals",
		Source: func(context.Context, string) error {
			sourceCalled.Store(true)
			return nil
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		releaseErr = client.ReleaseLegacyHostedHold(
			context.WithValue(ctx, activationSocketKey{}, socket),
			doc.id,
			doc.incarnation,
			ops,
		)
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

	observerCtx, cancelObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer cancelObserver()
	require.Eventually(t, func() bool {
		var claimed bool
		queryErr := owner.Pool.QueryRow(observerCtx, `SELECT claim IS NOT NULL FROM document_deletions WHERE document_id=$1`, string(doc.id)).Scan(&claimed)
		return queryErr == nil && claimed
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond)

	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "ReleaseLegacyHostedHold")
	require.ErrorIs(t, releaseErr, pgconn.ErrConnClosed)
	require.False(t, sourceCalled.Load())
	require.True(t, conn.IsClosed())
	assertDedicatedSocketClosed(t, socket)
	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))

	row := snapshotHeldClaim(ctx, t, owner, doc.id)
	require.Nil(t, row.claim)
	socket.stopWatchdog()
}

func TestEndDedicatedSessionAfterCleanup(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	ctx := t.Context()

	client, countedPtr := countingDedicatedClient(t, dsn, nil)
	conn, err := pgx.ConnectConfig(context.WithValue(ctx, countedDialKey{}, struct{}{}), client.Pool.Config().ConnConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	counted := countedPtr.Load()
	require.NotNil(t, counted)
	require.Zero(t, counted.closes.Load())

	require.NoError(t, conn.Close(ctx))
	<-conn.PgConn().CleanupDone()
	before := counted.closes.Load()
	require.Greater(t, before, int32(0))

	endDedicatedSession(ctx, conn)
	require.Equal(t, before, counted.closes.Load())
	endLostSession(conn)
	require.Equal(t, before, counted.closes.Load())
}

func TestEndLostSessionIgnoresHealthyConnections(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		require.NotPanics(t, func() { endLostSession(nil) })
	})

	t.Run("healthy", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		ctx := t.Context()

		client, countedPtr := countingDedicatedClient(t, dsn, nil)
		conn, err := pgx.ConnectConfig(context.WithValue(ctx, countedDialKey{}, struct{}{}), client.Pool.Config().ConnConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close(context.Background()) })

		counted := countedPtr.Load()
		require.NotNil(t, counted)
		require.Zero(t, counted.closes.Load())

		endLostSession(conn)
		require.Zero(t, counted.closes.Load())
		require.False(t, conn.IsClosed())

		var one int
		require.NoError(t, conn.QueryRow(ctx, `SELECT 1`).Scan(&one))
		require.Equal(t, 1, one)
	})
}

// assertPooledLockSessionEnds runs call on a pooled connection whose response
// to lockSQL is lost after PostgreSQL grants the session advisory lock. The
// release path must close the socket before call returns, so the backend and
// its lock end while pgx's own cleanup is still parked. verify then proves the
// lock is free for the next holder.
func assertPooledLockSessionEnds(
	t *testing.T,
	lockSQL string,
	call func(ctx context.Context, client *Client) error,
	verify func(ctx context.Context, t *testing.T, owner *Client, deadline time.Time),
) {
	t.Helper()
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := dedicatedTestDatabase(t, dsn)
	ctx := t.Context()

	socket, trace := activationFaultFixture(t, lockSQL, activationLoseRead)
	client := activationFaultClient(t, dsn, trace, nil, func(cfg *pgxpool.Config) {
		// Send the lock statement in one round-trip so the fault drops the
		// response after PostgreSQL grants the lock.
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	})
	// Occupy the warm pooled connection so the call dials a new session, which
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

	observerCtx, cancelObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer cancelObserver()
	require.Eventually(t, func() bool {
		var count int
		lockErr := owner.Pool.QueryRow(observerCtx, `SELECT count(*) FROM pg_locks
			WHERE pid=$1 AND locktype='advisory' AND granted`, pid).Scan(&count)
		return lockErr == nil && count >= 1
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond)

	close(socket.releaseRead)
	awaitDedicatedDone(t, done, started.Add(5*time.Second), "release")
	require.Error(t, callErr)
	require.True(t, conn.IsClosed())
	assertDedicatedSocketClosed(t, socket)

	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	verifyCtx, cancelVerify := context.WithDeadline(ctx, started.Add(6*time.Second))
	defer cancelVerify()
	verify(verifyCtx, t, owner, started.Add(6*time.Second))
	socket.stopWatchdog()
}

func TestActivateDeletionEndsLostLockSession(t *testing.T) {
	assertPooledLockSessionEnds(t, `SELECT pg_advisory_lock($1)`,
		func(ctx context.Context, client *Client) error {
			_, err := client.ActivateDeletion(ctx)
			return err
		},
		func(ctx context.Context, t *testing.T, owner *Client, _ time.Time) {
			_, err := owner.ActivateDeletion(ctx)
			require.NoError(t, err)
		})
}

func TestOrdinaryRemovalEndsLostLockSession(t *testing.T) {
	id := fixtureShapedID()
	var removed atomic.Bool
	assertPooledLockSessionEnds(t, "SELECT pg_advisory_lock("+fixtureDocumentLockKey+")",
		func(ctx context.Context, client *Client) error {
			return client.WithOrdinaryRemoval(ctx, id, func(context.Context) error {
				removed.Store(true)
				return nil
			})
		},
		func(ctx context.Context, t *testing.T, owner *Client, _ time.Time) {
			require.False(t, removed.Load())
			tx, err := owner.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			var free bool
			require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+fixtureDocumentLockKey+`)`, string(id)).Scan(&free))
			require.True(t, free)
		})
}

func TestExactScopeIndexesEndLostLockSession(t *testing.T) {
	assertPooledLockSessionEnds(t, `SELECT pg_advisory_lock($1)`,
		func(ctx context.Context, client *Client) error {
			return client.ensureExactScopeIndexes(ctx, VectorTable("g1"))
		},
		func(ctx context.Context, t *testing.T, owner *Client, _ time.Time) {
			tx, err := owner.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			var free bool
			require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, vectorIndexLockID).Scan(&free))
			require.True(t, free)
		})
}
