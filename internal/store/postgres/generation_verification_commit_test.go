package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type stubCommitTx struct {
	pgx.Tx
	commitErr error
}

func (s stubCommitTx) Commit(context.Context) error { return s.commitErr }

func TestCommitVerificationStepMarksUnconfirmedCommits(t *testing.T) {
	t.Parallel()

	retryable := retryableFailure{retry: true}
	require.True(t, pgconn.SafeToRetry(retryable))

	cases := []struct {
		name        string
		err         error
		unconfirmed bool
	}{
		{name: "nil", err: nil, unconfirmed: false},
		{name: "tx commit rollback", err: pgx.ErrTxCommitRollback, unconfirmed: false},
		{
			name:        "unique violation error",
			err:         &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "23505", Message: "duplicate key"},
			unconfirmed: false,
		},
		{
			name:        "connection failure class 08",
			err:         &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08006", Message: "connection failure"},
			unconfirmed: true,
		},
		{
			name:        "statement completion unknown 40003",
			err:         &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "40003", Message: "statement completion unknown"},
			unconfirmed: true,
		},
		{
			name:        "fatal admin shutdown 57P01",
			err:         &pgconn.PgError{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P01", Message: "terminating connection"},
			unconfirmed: true,
		},
		{name: "conn closed", err: pgconn.ErrConnClosed, unconfirmed: true},
		{name: "safe to retry", err: retryable, unconfirmed: false},
		{name: "plain context canceled", err: context.Canceled, unconfirmed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := commitVerificationStep(t.Context(), stubCommitTx{commitErr: tc.err})
			if tc.err == nil {
				require.NoError(t, got)
				return
			}
			require.ErrorIs(t, got, tc.err)
			if tc.unconfirmed {
				require.ErrorIs(t, got, ErrGenerationCommitUnconfirmed)
			} else {
				require.NotErrorIs(t, got, ErrGenerationCommitUnconfirmed)
			}
		})
	}
}

// TestBeginVerificationLostCommitReplyIsUnconfirmed drops the COMMIT reply
// below the transport after PostgreSQL has committed the revocation. TLS is not
// separately repeated here because activationSocket sits below TLS and
// TestGenerationFenceEndsLostSessionTLS covers TLS disposal.
func TestBeginVerificationLostCommitReplyIsUnconfirmed(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	ctx := t.Context()
	require.NoError(t, owner.RunMigrations(ctx))

	env := fenceLossEnv{owner: owner, generation: "g_begin_lost"}
	prepareFenceLossState(t, &env, true, true, false)

	socket, trace := activationFaultFixture(t, "commit", activationLoseRead)
	client := activationFaultClient(t, dsn, trace, nil)
	fence := openActivationFence(context.WithValue(ctx, activationSocketKey{}, socket), t, client, env.generation)
	pid := fence.conn.PgConn().PID()

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	t.Cleanup(cancel)
	type beginResult struct {
		frozenAt time.Time
		err      error
	}
	result := make(chan beginResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		frozenAt, err := fence.BeginVerification(callCtx)
		result <- beginResult{frozenAt: frozenAt, err: err}
	}()
	t.Cleanup(func() {
		socket.stopWatchdog()
		_ = socket.Close()
		<-done
		if fence.conn.IsClosed() {
			<-fence.conn.PgConn().CleanupDone()
		}
	})

	started := awaitActivationSocket(t, socket)
	observerCtx, stopObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer stopObserver()
	require.Eventually(t, func() bool {
		row, err := owner.Generation(observerCtx, env.generation)
		return err == nil && row != nil && row.State == StateStaging &&
			row.CorpusDigest == "" && row.VerifiedAt == nil && string(row.Verification) == "null"
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond, "PostgreSQL must commit the revocation before the client loses the reply")
	close(socket.releaseRead)

	timer := time.NewTimer(time.Until(started.Add(5 * time.Second)))
	defer timer.Stop()
	var res beginResult
	select {
	case res = <-result:
	case <-timer.C:
		t.Fatal("BeginVerification did not return before the deadline")
	}

	require.True(t, res.frozenAt.IsZero(), "an unconfirmed BeginVerification commit must return a zero freeze timestamp")
	require.ErrorIs(t, res.err, ErrGenerationCommitUnconfirmed)
	require.ErrorIs(t, res.err, pgconn.ErrConnClosed)
	require.False(t, pgconn.SafeToRetry(res.err))
	assertActivationSocketClosed(t, socket, fence)

	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	require.Zero(t, activationAdvisoryLocks(ctx, t, owner, pid))
	next, err := owner.FenceGeneration(ctx, env.generation)
	require.NoError(t, err, "another session acquires the fence before Close runs")
	next.Close(ctx)
	assertVectorStateLock(ctx, t, owner, false)

	fence.Close(ctx)
	fence.Close(ctx)
	require.Equal(t, []string{"begin", "commit"}, trace.controls())
	socket.stopWatchdog()
}

// TestRecordVerificationLostCommitReplyIsUnconfirmed drops the COMMIT reply
// below the transport after PostgreSQL has committed the approval. TLS is not
// separately repeated here because activationSocket sits below TLS and
// TestGenerationFenceEndsLostSessionTLS covers TLS disposal.
func TestRecordVerificationLostCommitReplyIsUnconfirmed(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	ctx := t.Context()
	require.NoError(t, owner.RunMigrations(ctx))

	env := fenceLossEnv{owner: owner, generation: "g_record_lost"}
	prepareFenceLossState(t, &env, true, false, false)

	socket, trace := activationFaultFixture(t, "commit", activationLoseRead)
	client := activationFaultClient(t, dsn, trace, nil)
	fence := openActivationFence(context.WithValue(ctx, activationSocketKey{}, socket), t, client, env.generation)
	pid := fence.conn.PgConn().PID()

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	t.Cleanup(cancel)
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- fence.RecordVerification(callCtx, time.Time{}, fenceLossDigest, json.RawMessage(`{"passed":true}`))
	}()
	t.Cleanup(func() {
		socket.stopWatchdog()
		_ = socket.Close()
		<-done
		if fence.conn.IsClosed() {
			<-fence.conn.PgConn().CleanupDone()
		}
	})

	started := awaitActivationSocket(t, socket)
	observerCtx, stopObserver := context.WithDeadline(ctx, started.Add(4*time.Second))
	defer stopObserver()
	require.Eventually(t, func() bool {
		row, err := owner.Generation(observerCtx, env.generation)
		return err == nil && row != nil && row.State == StateVerified &&
			row.CorpusDigest == fenceLossDigest && row.VerifiedAt != nil
	}, time.Until(started.Add(4*time.Second)), 20*time.Millisecond, "PostgreSQL must commit the approval before the client loses the reply")
	close(socket.releaseRead)

	err := activationResult(t, result, started.Add(5*time.Second))
	require.ErrorIs(t, err, ErrGenerationCommitUnconfirmed)
	require.ErrorIs(t, err, pgconn.ErrConnClosed)
	require.False(t, pgconn.SafeToRetry(err))
	assertActivationSocketClosed(t, socket, fence)

	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	require.Zero(t, activationAdvisoryLocks(ctx, t, owner, pid))
	next, err := owner.FenceGeneration(ctx, env.generation)
	require.NoError(t, err, "another session acquires the fence before Close runs")
	next.Close(ctx)
	assertVectorStateLock(ctx, t, owner, false)

	fence.Close(ctx)
	fence.Close(ctx)
	require.Equal(t, []string{"begin", "commit"}, trace.controls())
	socket.stopWatchdog()
}

func TestVerificationCommitRefusalIsBare(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))

	const refusalMessage = "fixture rejected verification at commit"
	grantExec(t, owner, `CREATE FUNCTION abort_verification_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION '`+refusalMessage+`'; END $$`)

	installTrigger := func(t *testing.T, generation string) {
		t.Helper()
		grantExec(t, owner, `CREATE CONSTRAINT TRIGGER abort_verification_commit AFTER UPDATE ON vector_generations
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.name = '`+generation+`')
 EXECUTE FUNCTION abort_verification_commit()`)
		t.Cleanup(func() {
			_, err := owner.Pool.Exec(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS abort_verification_commit ON vector_generations`)
			require.NoError(t, err)
		})
	}

	t.Run("begin verification", func(t *testing.T) {
		ctx := t.Context()
		env := fenceLossEnv{owner: owner, generation: "g_refuse_begin"}
		prepareFenceLossState(t, &env, true, true, false)
		before, err := owner.Generation(ctx, env.generation)
		require.NoError(t, err)
		require.NotNil(t, before)
		require.Equal(t, StateVerified, before.State)

		installTrigger(t, env.generation)

		trace := &activationTrace{}
		client := activationFaultClient(t, dsn, trace, nil)
		fence := openActivationFence(ctx, t, client, env.generation)
		frozenAt, err := fence.BeginVerification(ctx)
		require.True(t, frozenAt.IsZero())
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, refusalMessage, pgErr.Message)
		require.NotErrorIs(t, err, ErrGenerationCommitUnconfirmed)
		require.True(t, errors.Is(err, trace.query(t, "commit").err))
		require.False(t, fence.conn.IsClosed())

		after, err := owner.Generation(ctx, env.generation)
		require.NoError(t, err)
		require.Equal(t, before, after)

		fence.Close(ctx)
		require.Equal(t, []string{"begin", "commit", "unlock"}, trace.controls())
	})

	t.Run("record verification", func(t *testing.T) {
		ctx := t.Context()
		env := fenceLossEnv{owner: owner, generation: "g_refuse_record"}
		prepareFenceLossState(t, &env, true, false, false)
		before, err := owner.Generation(ctx, env.generation)
		require.NoError(t, err)
		require.NotNil(t, before)
		require.Equal(t, StateStaging, before.State)

		installTrigger(t, env.generation)

		trace := &activationTrace{}
		client := activationFaultClient(t, dsn, trace, nil)
		fence := openActivationFence(ctx, t, client, env.generation)
		err = fence.RecordVerification(ctx, time.Time{}, fenceLossDigest, json.RawMessage(`{"passed":true}`))
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, refusalMessage, pgErr.Message)
		require.NotErrorIs(t, err, ErrGenerationCommitUnconfirmed)
		require.True(t, errors.Is(err, trace.query(t, "commit").err))
		require.False(t, fence.conn.IsClosed())

		after, err := owner.Generation(ctx, env.generation)
		require.NoError(t, err)
		require.Equal(t, before, after)

		fence.Close(ctx)
		require.Equal(t, []string{"begin", "commit", "unlock"}, trace.controls())
	})
}
