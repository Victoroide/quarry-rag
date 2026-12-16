package postgres

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestWriterAttemptsMixedVersions(t *testing.T) {
	t.Run("database without the migration keeps the dispatch mark", func(t *testing.T) {
		dsn := startTestDatabase(t)
		c := migrationTestClient(t, dsn)
		applyMigrationsExcept(t, c, 50, settlementPagesMigration)
		grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
		var marked bool
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
			return domain.DispatchExternalWriter(ctx, testWriterTarget, func(ctx context.Context) (domain.ExternalWriterReply, error) {
				require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pending_provider FROM vector_writer_operations`).Scan(&marked))
				return domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}, nil
			})
		}))
		require.True(t, marked)
		require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`), "an unsettled attempt keeps the row, as before")
	})
	t.Run("login without the attempt grants is refused by name", func(t *testing.T) {
		c, dsn := attemptDatabase(t, false)
		for _, missing := range []string{
			"vector_writer_operation_attempt", "vector_writer_operation_attempt_reply", "vector_writer_operation_release",
		} {
			roles := newGrantRoles(t, dsn, "legacy")
			grants := []string{
				"vector_writer_operation_attempt(uuid,uuid,integer,text,text)",
				"vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text)",
				"vector_writer_operation_release(uuid,uuid,boolean)",
			}
			var granted []string
			for _, grant := range grants {
				if !strings.HasPrefix(grant, missing+"(") {
					granted = append(granted, grant)
				}
			}
			grantExec(t, c, roles.sql(`CREATE ROLE {legacy} LOGIN PASSWORD 'fixture-password';
				GRANT EXECUTE ON FUNCTION vector_writer_state(),
				vector_writer_operations_enabled(),
				vector_writer_operation_begin(uuid,uuid,text,text,text,text,integer,timestamptz),
				vector_writer_operation_mark(uuid,uuid), vector_writer_operation_finish(uuid,uuid),
				`+strings.Join(granted, ", ")+` TO {legacy}`))
			writer := writerLogin(t, dsn, roles.name("legacy"))
			err := writer.RunWriterOperation(t.Context(), domain.WriterOperationReconcile, "scoped", func(context.Context) error {
				t.Fatal("work ran without the attempt grants")
				return nil
			})
			require.ErrorContains(t, err, "writer attempt privileges are required: EXECUTE on "+missing)
			require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`), "a refused login reserves nothing")
		}
	})
	t.Run("partial attempt schema is refused", func(t *testing.T) {
		c, _ := attemptDatabase(t, false)
		grantExec(t, c, `DROP FUNCTION vector_writer_operation_release(uuid,uuid,boolean)`)
		err := c.RunWriterOperation(t.Context(), domain.WriterOperationReconcile, "scoped", func(context.Context) error {
			t.Fatal("work ran on a partial schema")
			return nil
		})
		require.ErrorContains(t, err, "incomplete writer attempt schema")
	})
}

func TestWriterAttemptsAreJournaled(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	type row struct {
		Provider, Namespace, Outcome string
		LSN, RequestID               *string
	}
	read := func() []row {
		rows, err := c.Pool.Query(t.Context(), `SELECT provider, coalesce(namespace,''), outcome, request_lsn::text, request_id
			FROM vector_writer_operation_attempts ORDER BY attempt_seq`)
		require.NoError(t, err)
		defer rows.Close()
		var result []row
		for rows.Next() {
			var r row
			require.NoError(t, rows.Scan(&r.Provider, &r.Namespace, &r.Outcome, &r.LSN, &r.RequestID))
			result = append(result, r)
		}
		require.NoError(t, rows.Err())
		return result
	}
	pineconeTarget := func(namespace string) domain.ExternalWriterTarget {
		return domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: namespace}
	}
	s3Target := domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderS3}
	dispatch := func(ctx context.Context, target domain.ExternalWriterTarget, reply domain.ExternalWriterReply) {
		require.NoError(t, domain.DispatchExternalWriter(ctx, target, func(context.Context) (domain.ExternalWriterReply, error) { return reply, nil }))
	}

	t.Run("settled in process finishes the row", func(t *testing.T) {
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			dispatch(ctx, s3Target, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestID: "ABC123"})
			dispatch(ctx, s3Target, domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected, RequestID: "ignored"})
			dispatch(ctx, pineconeTarget("ns"), domain.ExternalWriterReply{Outcome: domain.ExternalWriterNotSent})
			var inFlight int
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM vector_writer_operation_attempts WHERE outcome='pending'`).Scan(&inFlight))
			require.Zero(t, inFlight, "every reply is committed before the next attempt")
			return nil
		}))
		require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
		require.Empty(t, read(), "the finished row takes its attempts")
	})

	t.Run("acknowledged pinecone mutations release the row with their evidence", func(t *testing.T) {
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationReconcile, "scoped", func(ctx context.Context) error {
			dispatch(ctx, pineconeTarget("b"), domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 9, HasLSN: true})
			dispatch(ctx, pineconeTarget("a"), domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 18446744073709551615, HasLSN: true})
			dispatch(ctx, pineconeTarget("a"), domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected, RequestLSN: 77, HasLSN: true})
			dispatch(ctx, s3Target, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestID: "not valid", RequestLSN: 5, HasLSN: true})
			return nil
		}))
		require.Equal(t, []row{
			{"pinecone", "b", "acknowledged", attemptStrPtr("9"), nil},
			{"pinecone", "a", "acknowledged", attemptStrPtr("18446744073709551615"), nil},
			{"pinecone", "a", "rejected", nil, nil},
			{"s3", "", "acknowledged", nil, nil},
		}, read())
		var operation, sender uuid.UUID
		var released bool
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT operation_id, sender_id, released_at IS NOT NULL FROM vector_writer_operations`).Scan(&operation, &sender, &released))
		require.True(t, released)
		require.Equal(t, writerOperationSender(), sender)
		candidate := candidateOf(t, c, operation)
		require.Nil(t, candidate.blocking)
		require.Equal(t, []string{"a", "b"}, candidate.namespaces)
		require.Equal(t, []string{"18446744073709551615", "9"}, candidate.lsns)
		host := attemptStrPtr(attemptFixtureHost)
		require.False(t, settleAttempts(t, c, operation, sender, host, []string{"a", "b"}, []string{"18446744073709551615", "8"}))
		require.True(t, settleAttempts(t, c, operation, sender, host, []string{"a", "b"}, []string{"18446744073709551615", "9"}))
		require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
	})

	t.Run("a lost reply is kept as unconfirmed", func(t *testing.T) {
		defer grantExec(t, c, `DELETE FROM vector_writer_operations`)
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			dispatch(ctx, pineconeTarget(""), domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed})
			return nil
		}))
		var operation uuid.UUID
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT operation_id FROM vector_writer_operations`).Scan(&operation))
		requireBlocking(t, c, operation, "attempt_unconfirmed")
	})

	t.Run("an acknowledgement without a sequence number is kept", func(t *testing.T) {
		defer grantExec(t, c, `DELETE FROM vector_writer_operations`)
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			dispatch(ctx, pineconeTarget("ns"), domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged})
			return nil
		}))
		var operation uuid.UUID
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT operation_id FROM vector_writer_operations`).Scan(&operation))
		requireBlocking(t, c, operation, "lsn_missing")
	})

	t.Run("an unconfirmed SQL reply releases the row as unconfirmed", func(t *testing.T) {
		defer grantExec(t, c, `DELETE FROM vector_writer_operations`)
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			_, err := execWriterSQL(ctx, failingExecer{}, `SELECT 1`)
			require.Error(t, err)
			return nil
		}))
		var operation uuid.UUID
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT operation_id FROM vector_writer_operations`).Scan(&operation))
		requireBlocking(t, c, operation, "sql_unconfirmed")
	})

	t.Run("a failed reply write leaves the attempt pending", func(t *testing.T) {
		defer grantExec(t, c, `DELETE FROM vector_writer_operations`)
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			grantExecContext(ctx, t, c, `ALTER FUNCTION vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text) RENAME TO attempt_reply_hidden`)
			defer grantExecContext(ctx, t, c, `ALTER FUNCTION attempt_reply_hidden(uuid,uuid,integer,text,numeric,text) RENAME TO vector_writer_operation_attempt_reply`)
			err := domain.DispatchExternalWriter(ctx, s3Target, func(context.Context) (domain.ExternalWriterReply, error) {
				return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}, nil
			})
			require.NoError(t, err, "the provider's answer is not the reply write's error")
			return nil
		}))
		var operation uuid.UUID
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT operation_id FROM vector_writer_operations`).Scan(&operation))
		requireBlocking(t, c, operation, "attempt_pending")
		var pending *ErrWriterOperationsPending
		require.ErrorAs(t, c.FreezeWriters(t.Context(), "g2"), &pending, "an unsettled row still blocks freeze")
	})

	t.Run("a refused registration sends nothing and keeps the row", func(t *testing.T) {
		defer grantExec(t, c, `DELETE FROM vector_writer_operations`)
		sent := 0
		err := c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			grantExecContext(ctx, t, c, `UPDATE vector_writer_operations SET released_at=clock_timestamp()`)
			first := domain.DispatchExternalWriter(ctx, s3Target, func(context.Context) (domain.ExternalWriterReply, error) {
				sent++
				return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}, nil
			})
			second := domain.DispatchExternalWriter(ctx, s3Target, func(context.Context) (domain.ExternalWriterReply, error) {
				sent++
				return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}, nil
			})
			require.Error(t, first)
			require.Error(t, second, "a failed registration is sticky")
			return first
		})
		require.ErrorContains(t, err, "reservation missing")
		require.Zero(t, sent)
		require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
	})
}

type failingExecer struct{}

func (failingExecer) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, &pgconn.PgError{Code: "08006", SeverityUnlocalized: "FATAL"}
}

// recordingTracer lists every statement a connection sends.
type recordingTracer struct {
	mu         sync.Mutex
	statements []string
}

func (r *recordingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, strings.TrimSpace(data.SQL))
	return ctx
}

func (r *recordingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *recordingTracer) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.statements
	r.statements = nil
	return taken
}

var (
	journalCall = regexp.MustCompile(`vector_writer_operation_(begin|mark|finish|attempt|attempt_reply|release)\(\$1`)
	attemptCall = regexp.MustCompile(`vector_writer_operation_attempt(_reply)?\(\$1`)
)

func countStatements(statements []string, match func(string) bool) int {
	count := 0
	for _, statement := range statements {
		if match(statement) {
			count++
		}
	}
	return count
}

func TestWriterAttemptsBarrierDisabled(t *testing.T) {
	tracer := &recordingTracer{}
	c, _ := attemptDatabase(t, false, func(config *pgxpool.Config) { config.ConnConfig.Tracer = tracer })
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=FALSE`)
	ctx := t.Context()
	tracer.take()
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
		require.False(t, domain.HasExternalWriterDispatch(ctx))
		return domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
			return writerTestReply(false), nil
		})
	}))
	for _, statement := range tracer.take() {
		require.NotRegexp(t, journalCall, statement, "a disabled barrier calls no journal function")
		require.NotContains(t, statement, "vector_writer_operation_attempt", "a disabled barrier looks for no attempt journal")
		require.NotContains(t, statement, "vector_writer_operation_release", "a disabled barrier looks for no attempt journal")
	}

	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	tracer.take()
	commits := func(dispatches int) (commitCount, attemptStatements int) {
		require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			for range dispatches {
				if err := domain.DispatchExternalWriter(ctx, testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
					return writerTestReply(true), nil
				}); err != nil {
					return err
				}
			}
			return nil
		}))
		statements := tracer.take()
		return countStatements(statements, func(s string) bool { return strings.EqualFold(s, "commit") }),
			countStatements(statements, func(s string) bool { return attemptCall.MatchString(s) })
	}
	baseCommits, baseAttempts := commits(0)
	require.Zero(t, baseAttempts)
	for _, dispatches := range []int{1, 3} {
		gotCommits, gotAttempts := commits(dispatches)
		require.Equal(t, 2*dispatches, gotAttempts, "an attempt and its reply per provider request")
		require.Equal(t, baseCommits+2*dispatches, gotCommits, "each provider request adds exactly two commits")
	}
}

// TestWriterDeleteLSNReachesJournal records the replies of a guarded Pinecone
// delete sent over the HTTP data plane and reads them back as settlement
// evidence. A delete acknowledged without a sequence number stays blocked.
func TestWriterDeleteLSNReachesJournal(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	target := domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: "__default__"}
	deleteWith := func(replies ...domain.ExternalWriterReply) uuid.UUID {
		t.Helper()
		require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationDelete, "doc", func(ctx context.Context) error {
			for _, reply := range replies {
				// One attempt per 1,000-ID batch.
				if err := domain.DispatchExternalWriter(ctx, target, func(context.Context) (domain.ExternalWriterReply, error) {
					return reply, nil
				}); err != nil {
					return err
				}
			}
			return nil
		}))
		var operation uuid.UUID
		var released bool
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT operation_id, released_at IS NOT NULL FROM vector_writer_operations
			ORDER BY started_at DESC LIMIT 1`).Scan(&operation, &released))
		require.True(t, released, "an acknowledged Pinecone delete releases its row for settlement")
		return operation
	}

	operation := deleteWith(
		domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 41, HasLSN: true},
		domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 42, HasLSN: true},
	)
	var lsns []string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT array_agg(request_lsn::text ORDER BY attempt_seq)
		FROM vector_writer_operation_attempts WHERE operation_id=$1 AND outcome='acknowledged' AND namespace='__default__'`, operation).Scan(&lsns))
	require.Equal(t, []string{"41", "42"}, lsns)
	candidate := candidateOf(t, c, operation)
	require.Nil(t, candidate.blocking)
	require.Equal(t, []string{"__default__"}, candidate.namespaces)
	require.Equal(t, []string{"42"}, candidate.lsns)

	requireBlocking(t, c, deleteWith(domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}), "lsn_missing")
}
