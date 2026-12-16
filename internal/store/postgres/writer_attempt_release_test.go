package postgres

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func commitAfterJournalCall(functionPrefix string) func(string) bool {
	var seen atomic.Bool
	return func(query string) bool {
		if strings.Contains(query, functionPrefix) {
			seen.Store(true)
			return false
		}
		return seen.Load() && strings.EqualFold(strings.TrimSpace(query), "commit")
	}
}

func terminateBackend(ctx context.Context, owner *Client, pid uint32) error {
	var killed bool
	err := owner.Pool.QueryRow(ctx, `SELECT pg_terminate_backend($1, 5000)`, pid).Scan(&killed)
	if err == nil && !killed {
		return errors.New("the intended transaction backend was not terminated")
	}
	return err
}

func settlementCandidates(ctx context.Context, t *testing.T, owner *Client, op uuid.UUID) attemptCandidate {
	t.Helper()
	var candidate attemptCandidate
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT blocking, namespaces, namespace_lsns::text[]
		FROM vector_writer_operation_settlement_candidates(10) WHERE operation_id=$1`, op).
		Scan(&candidate.blocking, &candidate.namespaces, &candidate.lsns))
	return candidate
}

func settleOperationReadCommitted(ctx context.Context, t *testing.T, owner *Client, op, sender uuid.UUID) bool {
	t.Helper()
	tx, err := owner.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, tx)
	var settled bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT vector_writer_operation_settle($1,$2,NULL,NULL,NULL)`, op, sender).Scan(&settled))
	require.NoError(t, tx.Commit(ctx))
	return settled
}

func TestWriterFinishFailureReleasesReservation(t *testing.T) {
	for _, mode := range []string{"terminate", "lost reply"} {
		t.Run(mode, func(t *testing.T) {
			var logBuf bytes.Buffer
			if mode == "lost reply" {
				testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logBuf, nil)))
			}
			owner, _ := attemptDatabase(t, true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			allowFailure := make(chan struct{})
			fail := sync.OnceFunc(func() { close(allowFailure) })
			defer fail()
			reached := make(chan struct{}, 1)
			innerErrors := make(chan error, 1)
			trace := &writerFaultTrace{
				match: commitAfterJournalCall("vector_writer_operation_finish($1"),
				before: func(_ context.Context, conn *pgx.Conn) {
					reached <- struct{}{}
					switch mode {
					case "terminate":
						innerErrors <- terminateBackend(ctx, owner, conn.PgConn().PID())
					case "lost reply":
						conn.PgConn().Conn().(*writerReplyFault).inject.Store(true)
						innerErrors <- nil
					}
				},
			}
			c := writerFaultClient(t, owner, trace, allowFailure)
			result := make(chan error, 1)
			go func() {
				result <- c.RunWriterOperation(ctx, domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
					if err := domain.DispatchExternalWriter(ctx, testS3Target, func(context.Context) (domain.ExternalWriterReply, error) {
						return domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestID: "REQ123"}, nil
					}); err != nil {
						return err
					}
					return domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
						return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}, nil
					})
				})
			}()
			select {
			case <-reached:
			case err := <-result:
				t.Fatalf("operation ended before finish commit: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case err := <-innerErrors:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "lost reply" {
				require.Eventually(t, func() bool {
					return countRows(t, owner, `SELECT count(*) FROM vector_writer_operations`) == 0
				}, 5*time.Second, 20*time.Millisecond, "the finish commit must reach the server before the reply is lost")
			}
			fail()
			var err error
			select {
			case err = <-result:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var finish *WriterOperationFinishError
			require.ErrorAs(t, err, &finish)
			if mode == "lost reply" {
				require.Zero(t, countRows(t, owner, `SELECT count(*) FROM vector_writer_operations`))
				require.NotContains(t, logBuf.String(), "writer operation release unconfirmed")
				require.NoError(t, owner.FreezeWriters(ctx, "g2"))
				return
			}
			var op, sender uuid.UUID
			var released, sqlUnconfirmed bool
			require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT operation_id, sender_id, released_at IS NOT NULL, sql_unconfirmed
				FROM vector_writer_operations`).Scan(&op, &sender, &released, &sqlUnconfirmed))
			require.Equal(t, finish.OperationID, op)
			require.Equal(t, writerOperationSender(), sender)
			require.True(t, released)
			require.False(t, sqlUnconfirmed)
			type attemptRow struct {
				seq      int
				provider string
				outcome  string
			}
			rows, queryErr := owner.Pool.Query(ctx, `SELECT attempt_seq, provider, outcome
				FROM vector_writer_operation_attempts WHERE operation_id=$1 ORDER BY attempt_seq`, op)
			require.NoError(t, queryErr)
			defer rows.Close()
			var attempts []attemptRow
			for rows.Next() {
				var row attemptRow
				require.NoError(t, rows.Scan(&row.seq, &row.provider, &row.outcome))
				attempts = append(attempts, row)
			}
			require.NoError(t, rows.Err())
			require.Equal(t, []attemptRow{
				{seq: 1, provider: domain.ExternalWriterProviderS3, outcome: "acknowledged"},
				{seq: 2, provider: domain.ExternalWriterProviderPinecone, outcome: "rejected"},
			}, attempts)
			candidate := settlementCandidates(ctx, t, owner, op)
			require.Nil(t, candidate.blocking)
			require.Empty(t, candidate.namespaces)
			require.Empty(t, candidate.lsns)
			require.True(t, settleOperationReadCommitted(ctx, t, owner, op, sender))
			require.NoError(t, owner.FreezeWriters(ctx, "g2"))
		})
	}
}

func TestWriterFinishFailureWithoutAttemptJournal(t *testing.T) {
	dsn := startTestDatabase(t)
	tracer := &recordingTracer{}
	c := migrationTestClient(t, dsn, func(config *pgxpool.Config) { config.ConnConfig.Tracer = tracer })
	applyMigrationsExcept(t, c, 50, settlementPagesMigration)
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	ctx := t.Context()
	workErr := errors.New("receipt checkpoint failed")
	err := c.RunWriterOperation(ctx, domain.WriterOperationDelete, uuid.NewString(), func(ctx context.Context) error {
		require.NoError(t, domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
			return writerTestReply(true), nil
		}))
		grantExecContext(ctx, t, c, `DROP FUNCTION vector_writer_operation_finish(uuid,uuid)`)
		tracer.take()
		return workErr
	})
	statements := tracer.take()
	require.ErrorIs(t, err, workErr)
	var finish *WriterOperationFinishError
	require.ErrorAs(t, err, &finish)
	require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
	for _, stmt := range statements {
		require.NotContains(t, stmt, "vector_writer_operation_release(")
	}
}

type writerTraceChain []pgx.QueryTracer

func (c writerTraceChain) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, trace := range c {
		ctx = trace.TraceQueryStart(ctx, conn, data)
	}
	return ctx
}

func (c writerTraceChain) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	for _, trace := range c {
		trace.TraceQueryEnd(ctx, conn, data)
	}
}

func TestWriterRegistrationCommitLossRecordsRejection(t *testing.T) {
	for _, mode := range []string{"lost reply", "terminate", "canceled", "settled first"} {
		t.Run(mode, func(t *testing.T) {
			owner, _ := attemptDatabase(t, true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			workCtx, cancelWork := context.WithCancel(ctx)
			defer cancelWork()
			allowFailure := make(chan struct{})
			fail := sync.OnceFunc(func() { close(allowFailure) })
			defer fail()
			reached := make(chan struct{}, 1)
			innerErrors := make(chan error, 1)
			settledFirst := make(chan error, 1)
			regTrace := &writerFaultTrace{
				match: commitAfterJournalCall("vector_writer_operation_attempt($1"),
				before: func(_ context.Context, conn *pgx.Conn) {
					reached <- struct{}{}
					switch mode {
					case "lost reply":
						conn.PgConn().Conn().(*writerReplyFault).inject.Store(true)
						innerErrors <- nil
					case "terminate", "settled first":
						innerErrors <- terminateBackend(ctx, owner, conn.PgConn().PID())
					case "canceled":
						cancelWork()
						innerErrors <- nil
					}
				},
			}
			var trace pgx.QueryTracer = regTrace
			if mode == "settled first" {
				settleTrace := &writerFaultTrace{
					match: func(query string) bool {
						return strings.Contains(query, "vector_writer_operation_attempt_reply($1")
					},
					before: func(_ context.Context, _ *pgx.Conn) {
						var op, sender uuid.UUID
						err := owner.Pool.QueryRow(ctx, `SELECT operation_id, sender_id FROM vector_writer_operations`).Scan(&op, &sender)
						if err == nil {
							tx, txErr := owner.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
							if txErr != nil {
								err = txErr
							} else {
								var settled bool
								err = tx.QueryRow(ctx, `SELECT vector_writer_operation_settle($1,$2,NULL,NULL,NULL)`, op, sender).Scan(&settled)
								if err == nil {
									err = tx.Commit(ctx)
								}
								if err == nil && !settled {
									err = errors.New("expected settlement before rejection to succeed")
								}
								rollbackFencedWriterTx(ctx, tx)
							}
						}
						settledFirst <- err
					},
				}
				trace = writerTraceChain{regTrace, settleTrace}
			}
			c := writerFaultClient(t, owner, trace, allowFailure)
			var logBuf bytes.Buffer
			if mode == "settled first" {
				testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logBuf, nil)))
			}
			var sends atomic.Int32
			result := make(chan error, 1)
			go func() {
				result <- c.RunWriterOperation(workCtx, domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
					return domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
						sends.Add(1)
						return writerTestReply(true), nil
					})
				})
			}()
			select {
			case <-reached:
			case err := <-result:
				t.Fatalf("operation ended before registration commit: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case err := <-innerErrors:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "lost reply" {
				require.Eventually(t, func() bool {
					return countRows(t, owner, `SELECT count(*) FROM vector_writer_operation_attempts`) == 1
				}, 5*time.Second, 20*time.Millisecond, "the registration commit must reach the server before the reply is lost")
			}
			fail()
			var err error
			select {
			case err = <-result:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.ErrorContains(t, err, "confirm writer operation dispatch")
			require.Zero(t, sends.Load())
			if mode == "settled first" {
				select {
				case settleErr := <-settledFirst:
					require.NoError(t, settleErr)
				default:
					t.Fatal("attempt reply statement was not called after release")
				}
				require.Empty(t, logBuf.String())
				require.Zero(t, countRows(t, owner, `SELECT count(*) FROM vector_writer_operations`))
				require.Zero(t, countRows(t, owner, `SELECT count(*) FROM vector_writer_operation_attempts`))
				require.NoError(t, owner.FreezeWriters(ctx, "g2"))
				return
			}
			var op, sender uuid.UUID
			var released, sqlUnconfirmed, pendingProvider bool
			require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT operation_id, sender_id, released_at IS NOT NULL, sql_unconfirmed, pending_provider
				FROM vector_writer_operations`).Scan(&op, &sender, &released, &sqlUnconfirmed, &pendingProvider))
			require.Equal(t, writerOperationSender(), sender)
			require.True(t, released)
			require.False(t, sqlUnconfirmed)
			type attemptRow struct {
				seq     int
				outcome string
				replied bool
			}
			rows, queryErr := owner.Pool.Query(ctx, `SELECT attempt_seq, outcome, replied_at IS NOT NULL
				FROM vector_writer_operation_attempts WHERE operation_id=$1 ORDER BY attempt_seq`, op)
			require.NoError(t, queryErr)
			defer rows.Close()
			var attempts []attemptRow
			for rows.Next() {
				var row attemptRow
				require.NoError(t, rows.Scan(&row.seq, &row.outcome, &row.replied))
				attempts = append(attempts, row)
			}
			require.NoError(t, rows.Err())
			switch mode {
			case "lost reply":
				require.True(t, pendingProvider)
				require.Equal(t, []attemptRow{{seq: 1, outcome: "rejected", replied: true}}, attempts)
			case "terminate":
				require.False(t, pendingProvider)
				require.Empty(t, attempts)
			case "canceled":
				require.LessOrEqual(t, len(attempts), 1)
				if len(attempts) == 0 {
					require.False(t, pendingProvider)
				} else {
					require.True(t, pendingProvider)
					require.Equal(t, []attemptRow{{seq: 1, outcome: "rejected", replied: true}}, attempts)
				}
			}
			candidate := settlementCandidates(ctx, t, owner, op)
			require.Nil(t, candidate.blocking)
			require.Empty(t, candidate.namespaces)
			require.Empty(t, candidate.lsns)
			require.True(t, settleOperationReadCommitted(ctx, t, owner, op, sender))
			require.NoError(t, owner.FreezeWriters(ctx, "g2"))
		})
	}
}
