package postgres

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestSanitizeWriterProcessHost(t *testing.T) {
	require.Equal(t, "worker-01.internal", sanitizeWriterProcessHost("worker-01.internal"))
	maxHost := strings.Repeat("a", 255)
	require.Equal(t, maxHost, sanitizeWriterProcessHost(maxHost))
	require.Empty(t, sanitizeWriterProcessHost(maxHost+"a"))
	for _, bad := range []string{"host\nname", "host\rname", "host\x00name", "host\tname", "host\x7fname", "host\u2028name", "host\u0085name", string([]byte{0xff, 0xfe})} {
		require.Empty(t, sanitizeWriterProcessHost(bad))
	}
}

func TestWriterOperationJournalIdentifiesSender(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	roles := newGrantRoles(t, dsn, "meta_owner", "delete_writer")
	grantExec(t, admin, roles.sql(`CREATE EXTENSION IF NOT EXISTS pgcrypto;
		CREATE ROLE {meta_owner} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {delete_writer} LOGIN PASSWORD 'fixture-password';
		CREATE SCHEMA metadata AUTHORIZATION {meta_owner}`))
	owner := writerLogin(t, dsn, roles.name("meta_owner"), "metadata,public")
	require.NoError(t, owner.RunMigrations(ctx))
	grantExec(t, owner, roles.sql(`GRANT USAGE ON SCHEMA metadata TO {delete_writer};
		GRANT EXECUTE ON FUNCTION vector_writer_state(),
			vector_writer_operation_begin(uuid,uuid,text,text,text,text,integer,timestamptz),
			vector_writer_operation_mark(uuid,uuid), vector_writer_operation_finish(uuid,uuid),
			vector_writer_operation_attempt(uuid,uuid,integer,text,text),
			vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text),
			vector_writer_operation_release(uuid,uuid,boolean)
			TO {delete_writer};
		UPDATE vector_state SET writer_operations_enabled=TRUE`))
	writer := writerLogin(t, dsn, roles.name("delete_writer"), "metadata,public")

	var logBuf bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	for _, tc := range []struct {
		name      string
		bind      bool
		wantStore string
		wantHost  string
	}{
		{name: "unbound empty vector host"},
		{name: "bound hosted target", bind: true, wantStore: "pinecone", wantHost: "pinecone-fixture-host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caseCtx := t.Context()
			logBuf.Reset()
			if tc.bind {
				grantExec(t, owner, `SELECT vector_bind_legacy($1,$2,$3)`, tc.wantStore, "fixture-index", tc.wantHost)
			}
			var wantStore, wantTarget string
			var wantHost *string
			require.NoError(t, owner.Pool.QueryRow(caseCtx, `SELECT store, target, host FROM vector_writer_state()`).
				Scan(&wantStore, &wantTarget, &wantHost))
			// vector_writer_state() reports an unbound corpus as empty text
			// (legacy_host is NOT NULL DEFAULT ''), never as NULL. The journal
			// row must carry exactly what the gate returned.
			require.NotNil(t, wantHost)
			require.Equal(t, tc.wantStore, wantStore)
			require.Equal(t, tc.wantHost, *wantHost)
			if tc.bind {
				require.Equal(t, "fixture-index", wantTarget)
			} else {
				require.Empty(t, wantTarget)
			}

			target := "doc:" + uuid.NewString() + ":1"
			called := 0
			err := writer.RunWriterOperation(caseCtx, domain.WriterOperationDelete, target, func(cbCtx context.Context) error {
				called++
				var senderID uuid.UUID
				var writerRole, generation, kind, targetRef, processHost, vectorStore, vectorTarget string
				var processID int
				var processStartedAt time.Time
				var vectorHost *string
				require.NoError(t, owner.Pool.QueryRow(cbCtx, `
					SELECT sender_id, writer_role, generation, kind, target_reference,
					       process_host, process_id, process_started_at,
					       vector_store, vector_target, vector_host
					FROM vector_writer_operations`).Scan(
					&senderID, &writerRole, &generation, &kind, &targetRef,
					&processHost, &processID, &processStartedAt,
					&vectorStore, &vectorTarget, &vectorHost,
				))
				require.Equal(t, writerOperationSender(), senderID)
				require.Equal(t, roles.name("delete_writer"), writerRole)
				require.Equal(t, LegacyGeneration, generation)
				require.Equal(t, string(domain.WriterOperationDelete), kind)
				require.Equal(t, target, targetRef)
				require.Equal(t, writerOperationProcessHost(), processHost)
				require.Equal(t, os.Getpid(), processID)
				require.True(t, processStartedAt.Equal(writerOperationProcessStart.Truncate(time.Microsecond)),
					"process_started_at=%s want=%s", processStartedAt, writerOperationProcessStart.Truncate(time.Microsecond))
				require.Equal(t, wantStore, vectorStore)
				require.Equal(t, wantTarget, vectorTarget)
				require.Equal(t, wantHost, vectorHost)
				return domain.DispatchExternalWriter(cbCtx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) { return writerTestReply(true), nil })
			})
			require.NoError(t, err)
			require.Equal(t, 1, called)
			require.Empty(t, logBuf.String(), "admission, dispatch and finish must not log while locks or provider attempts run")
		})
	}
}

func TestExternalWriterSettlementIsMonotone(t *testing.T) {
	lost := errors.New("transport reply lost")
	for _, test := range []struct {
		name     string
		cancel   bool
		mark     error
		outcomes []bool
		settled  bool
	}{
		{name: "canceled before mark", cancel: true, outcomes: []bool{true}, settled: true},
		{name: "mark commit unknown", mark: lost, outcomes: []bool{true}},
		{name: "acknowledged", outcomes: []bool{true, true}, settled: true},
		{name: "unknown then acknowledged", outcomes: []bool{false, true}},
		{name: "acknowledged then unknown", outcomes: []bool{true, false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var marks, sends int
			state := externalWriterState{mark: func(context.Context) error {
				marks++
				return test.mark
			}}
			ctx = domain.WithExternalWriterDispatch(ctx, state.dispatch)
			if test.cancel {
				cancel()
			}
			for _, settled := range test.outcomes {
				err := domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
					sends++
					return writerTestReply(settled), nil
				})
				switch {
				case test.cancel:
					require.ErrorIs(t, err, context.Canceled)
				case test.mark != nil:
					require.ErrorIs(t, err, test.mark)
				default:
					require.NoError(t, err)
				}
			}
			if test.cancel {
				require.Zero(t, marks)
			} else {
				require.Equal(t, 1, marks)
			}
			if test.cancel || test.mark != nil {
				require.Zero(t, sends)
			} else {
				require.Equal(t, len(test.outcomes), sends)
			}
			require.Equal(t, test.settled, state.close())
			require.Error(t, state.dispatch(t.Context(), testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
				t.Fatal("closed reservation dispatched")
				return writerTestReply(true), nil
			}))
		})
	}
}

func TestWriterOperationsFreezeAfterGuardBackendLoss(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := c.Pool.Exec(ctx, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	require.NoError(t, err)
	err = c.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
		requireDedicatedSessionsContext(ctx, t, c, observer, 0)
		var pid uint32
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
		var terminated bool
		require.NoError(t, observer.QueryRow(ctx, `SELECT pg_terminate_backend($1,5000)`, pid).Scan(&terminated))
		require.True(t, terminated)
		c.Pool.Reset()
		freezeErr := c.FreezeWriters(ctx, "g2")
		var pending *ErrWriterOperationsPending
		require.ErrorAs(t, freezeErr, &pending)
		require.EqualValues(t, 1, pending.Count)
		require.Len(t, pending.OperationIDs, 1)
		state, stateErr := c.VectorState(ctx)
		require.NoError(t, stateErr)
		require.False(t, state.Frozen)
		for range 2 {
			require.NoError(t, domain.DispatchExternalWriter(ctx, testWriterTarget, func(ctx context.Context) (domain.ExternalWriterReply, error) {
				var marked bool
				require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pending_provider FROM vector_writer_operations`).Scan(&marked))
				require.True(t, marked, "the mark is committed before dispatch")
				return writerTestReply(true), nil
			}))
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, c.FreezeWriters(ctx, "g2"))
	require.NoError(t, c.FreezeWriters(ctx, "g2"))
	require.Error(t, c.FreezeWriters(ctx, "g3"))
	require.ErrorIs(t, c.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", func(context.Context) error {
		t.Fatal("freeze allowed callback")
		return nil
	}), domain.ErrWritersFrozen)
	require.NoError(t, c.ThawWriters(ctx))
}

func TestWriterOperationFreezeSeesReservationCommittedDuringLockWait(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	conn, err := pgx.ConnectConfig(ctx, c.Pool.Config().ConnConfig)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close(context.Background())) }()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, tx)
	operation, sender := uuid.New(), uuid.New()
	var enrolled bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT vector_writer_operation_begin($1,$2,$3,$4,$5,$6,$7,$8)`,
		operation, sender, LegacyGeneration, "reconcile", "scoped",
		writerOperationProcessHost(), os.Getpid(), writerOperationProcessStart.Truncate(time.Microsecond)).Scan(&enrolled))
	require.True(t, enrolled)

	freeze := make(chan error, 1)
	go func() { freeze <- c.FreezeWriters(ctx, "g2") }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := observer.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
			AND wait_event_type='Lock' AND query LIKE '%vector_state s WHERE singleton FOR UPDATE%')`).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 25*time.Millisecond)
	require.NoError(t, tx.Commit(ctx))
	var pending *ErrWriterOperationsPending
	require.ErrorAs(t, <-freeze, &pending)
	require.Equal(t, []uuid.UUID{operation}, pending.OperationIDs)
	require.Empty(t, c.writerSlots)
}

func TestWriterOperationRightsAndExactResolution(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	c := migrationTestClient(t, dsn)
	applyMigrationPrefix(t, c, 43)
	called := 0
	work := func(context.Context) error { called++; return nil }
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", work))
	roles := newGrantRoles(t, dsn, "maintenance", "other", "public_only")
	grantExec(t, c, roles.sql(`CREATE ROLE {maintenance} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {other} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {public_only} LOGIN PASSWORD 'fixture-password';
		GRANT EXECUTE ON FUNCTION vector_writer_state() TO {maintenance}, {other};
		ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO {public_only};
		ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO {public_only}`))
	require.NoError(t, c.RunMigrations(ctx))
	grantExec(t, c, roles.sql(`GRANT UPDATE (writer_operations_enabled) ON vector_state TO {maintenance}`))
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationReconcile, "scoped", work))
	require.Equal(t, 2, called)
	var count int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM vector_writer_operations`).Scan(&count))
	require.Zero(t, count)
	grantExec(t, c, roles.sql(`GRANT EXECUTE ON FUNCTION vector_writer_operations_enabled(),
		vector_writer_operation_begin(uuid,uuid,text,text,text,text,integer,timestamptz),
		vector_writer_operation_mark(uuid,uuid), vector_writer_operation_finish(uuid,uuid),
		vector_writer_operation_attempt(uuid,uuid,integer,text,text),
		vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text),
		vector_writer_operation_release(uuid,uuid,boolean) TO {maintenance}, {other}`))
	writer := writerLogin(t, dsn, roles.name("maintenance"))
	other := writerLogin(t, dsn, roles.name("other"))
	restricted := writerLogin(t, dsn, roles.name("public_only"))
	var enabled bool
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT vector_writer_operations_enabled()`).Scan(&enabled))
	require.False(t, enabled)
	_, err := restricted.Pool.Exec(ctx, `SELECT vector_writer_operations_enabled()`)
	requireSQLState(t, err, "42501")
	_, err = restricted.Pool.Exec(ctx, `SELECT * FROM vector_writer_operations`)
	requireSQLState(t, err, "42501")
	_, err = writer.Pool.Exec(ctx, `SELECT * FROM vector_writer_operation_drain_status()`)
	requireSQLState(t, err, "42501")
	_, err = writer.Pool.Exec(ctx, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	requireSQLState(t, err, "42501")
	require.ErrorContains(t, err, "requires the metadata schema owner")
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	id, sender := uuid.New(), uuid.New()
	startedAt := writerOperationProcessStart.Truncate(time.Microsecond)
	const begin = `SELECT vector_writer_operation_begin($1,$2,$3,$4,$5,$6,$7,$8)`
	for _, invalid := range []struct {
		id                          uuid.UUID
		generation, kind, reference string
		host                        string
		pid                         int
	}{
		{uuid.Nil, LegacyGeneration, "delete", "document", "worker", 1},
		{id, LegacyGeneration, "reconcile'; SELECT 1", "scope", "worker", 1},
		{id, LegacyGeneration, "reconcile", "credential=untrusted", "worker", 1},
		{id, LegacyGeneration, "reconcile", "scoped", "bad\nhost", 1},
		{id, LegacyGeneration, "reconcile", "scoped", strings.Repeat("h", 256), 1},
		{id, LegacyGeneration, "reconcile", "scoped", "worker", 0},
		{id, LegacyGeneration, "reconcile", "scoped", "worker", -1},
	} {
		_, err = writer.Pool.Exec(ctx, begin, invalid.id, sender, invalid.generation, invalid.kind, invalid.reference, invalid.host, invalid.pid, startedAt)
		require.Error(t, err)
	}
	for _, generation := range []string{"invalid generation", "different"} {
		var admitted bool
		require.NoError(t, writer.Pool.QueryRow(ctx, begin, id, sender, generation, "reconcile", "scoped", "worker", 1, startedAt).Scan(&admitted))
		require.False(t, admitted)
	}
	_, err = writer.Pool.Exec(ctx, begin, id, sender, LegacyGeneration, "reconcile", "scoped", "worker", 1, startedAt)
	require.NoError(t, err)
	_, err = writer.Pool.Exec(ctx, begin, id, sender, LegacyGeneration, "reconcile", "scoped", "worker", 1, startedAt)
	require.Error(t, err)
	var resolved bool
	require.NoError(t, other.Pool.QueryRow(ctx, `SELECT vector_writer_operation_finish($1,$2)`, id, sender).Scan(&resolved))
	require.False(t, resolved)
	require.NoError(t, other.Pool.QueryRow(ctx, `SELECT vector_writer_operation_mark($1,$2)`, id, sender).Scan(&resolved))
	require.False(t, resolved)
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT vector_writer_operation_mark($1,$2)`, id, sender).Scan(&resolved))
	require.True(t, resolved)
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT vector_writer_operation_finish($1,$2)`, id, uuid.New()).Scan(&resolved))
	require.False(t, resolved)
	for _, update := range []string{
		`UPDATE vector_state SET frozen=TRUE, frozen_at=clock_timestamp(), freeze_generation='g2'`,
		`UPDATE vector_state SET writer_operations_enabled=FALSE`,
	} {
		_, err = c.Pool.Exec(ctx, update)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23514", pgErr.Code)
		require.Equal(t, "vector_writer_operations_drained", pgErr.ConstraintName)
	}
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT vector_writer_operation_finish($1,$2)`, id, sender).Scan(&resolved))
	require.True(t, resolved)
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT vector_writer_operation_finish($1,$2)`, id, sender).Scan(&resolved))
	require.False(t, resolved)
}

func TestWriterOperationCancellationDuringSendKeepsReservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	state := externalWriterState{mark: func(context.Context) error { return nil }}
	go func() {
		done <- state.dispatch(ctx, testWriterTarget, func(ctx context.Context) (domain.ExternalWriterReply, error) {
			close(entered)
			<-release
			return writerTestReply(false), ctx.Err()
		})
	}()
	<-entered
	cancel()
	require.False(t, state.close())
	close(release)
	require.ErrorIs(t, <-done, context.Canceled)
	require.False(t, state.close())
}

func TestWriterOperationFinishFailurePreservesWorkErrorAndReservation(t *testing.T) {
	c := jobsDatabase(t)
	ctx := t.Context()
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	workErr := errors.New("receipt checkpoint failed")
	err := c.RunWriterOperation(ctx, domain.WriterOperationDelete, uuid.NewString(), func(ctx context.Context) error {
		require.NoError(t, domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) { return writerTestReply(true), nil }))
		grantExecContext(ctx, t, c, `DROP FUNCTION vector_writer_operation_finish(uuid,uuid)`)
		return workErr
	})
	require.ErrorIs(t, err, workErr)
	var finish *WriterOperationFinishError
	require.ErrorAs(t, err, &finish)
	var operation, sender uuid.UUID
	var released, sqlUnconfirmed bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT operation_id, sender_id, released_at IS NOT NULL, sql_unconfirmed FROM vector_writer_operations`).
		Scan(&operation, &sender, &released, &sqlUnconfirmed))
	require.Equal(t, operation, finish.OperationID)
	require.True(t, released)
	require.False(t, sqlUnconfirmed)
	var pending *ErrWriterOperationsPending
	require.ErrorAs(t, c.FreezeWriters(ctx, "g2"), &pending)
	require.True(t, settleOperationReadCommitted(ctx, t, c, operation, sender))
	require.NoError(t, c.FreezeWriters(ctx, "g2"))
}

func TestWriterOperationMissingReservationPreventsDispatch(t *testing.T) {
	c := jobsDatabase(t)
	ctx := t.Context()
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	err := c.RunWriterOperation(ctx, domain.WriterOperationDelete, uuid.NewString(), func(ctx context.Context) error {
		// Model a replacement database missing the acknowledged enrollment.
		grantExecContext(ctx, t, c, `DELETE FROM vector_writer_operations`)
		return domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
			t.Fatal("missing reservation allowed provider dispatch")
			return writerTestReply(false), nil
		})
	})
	require.ErrorContains(t, err, "reservation missing")
}

func TestWriterOperationDispatchWithFixtureRemovalAndOneConnection(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 1)
	c.EnableHostedVectorManifests(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	id := domain.DocumentID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("fixture-removal")).String())
	sends := 0
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationDelete, string(id), func(ctx context.Context) error {
		return c.WithOrdinaryRemoval(ctx, id, func(ctx context.Context) error {
			manifests, err := c.ListDocumentVectorManifests(ctx, id, "")
			require.NoError(t, err)
			require.Empty(t, manifests)
			return domain.DispatchExternalWriter(ctx, testWriterTarget, func(ctx context.Context) (domain.ExternalWriterReply, error) {
				var marked bool
				require.NoError(t, observer.QueryRow(ctx, `SELECT pending_provider FROM vector_writer_operations`).Scan(&marked))
				require.True(t, marked)
				sends++
				return writerTestReply(true), nil
			})
		})
	}))
	require.Equal(t, 1, sends)
	require.NoError(t, c.FreezeWriters(ctx, "g2"))
}

func TestWriterSQLSettlementIsMonotoneThroughDetachedCleanup(t *testing.T) {
	for _, test := range []struct {
		name    string
		err     error
		settled bool
	}{
		{"acknowledged rollback", pgx.ErrTxCommitRollback, true},
		{"acknowledged rejection", &pgconn.PgError{Code: "23514", SeverityUnlocalized: "ERROR"}, true},
		{"acknowledged statement cancellation", &pgconn.PgError{Code: "57014", SeverityUnlocalized: "ERROR"}, true},
		{"no matching row", pgx.ErrNoRows, true},
		{"client timeout", context.DeadlineExceeded, false},
		{"connection reset", &pgconn.PgError{Code: "08006", SeverityUnlocalized: "FATAL"}, false},
		{"completion unknown", &pgconn.PgError{Code: "40003", SeverityUnlocalized: "ERROR"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			state := &externalWriterState{}
			ctx = context.WithValue(ctx, writerSQLSettlementKey{}, state)
			cancel()
			detached := context.WithoutCancel(ctx)
			db := heldClaimTestDB{exec: func(context.Context, string, ...any) (pgconn.CommandTag, error) {
				return pgconn.CommandTag{}, test.err
			}}
			err := clearHeldDeletionClaim(detached, db, domain.DocumentID(uuid.NewString()), uuid.NewString(), uuid.NewString())
			require.ErrorIs(t, err, test.err)
			require.Equal(t, test.settled, retryWriterSQL(detached, err))
			require.NoError(t, observeWriterSQL(detached, nil))
			require.NoError(t, state.dispatch(detached, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) { return writerTestReply(true), nil }))
			require.Equal(t, test.settled, state.close())
		})
	}
}
