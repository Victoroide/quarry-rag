package postgres

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func settlementCandidate(t *testing.T, c *Client, operation uuid.UUID) WriterSettlementCandidate {
	t.Helper()
	candidates, err := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1000)
	require.NoError(t, err)
	for _, candidate := range candidates {
		if candidate.OperationID == operation {
			return candidate
		}
	}
	t.Fatalf("operation %s is not listed", operation)
	return WriterSettlementCandidate{}
}

func releaseAttemptOperation(t *testing.T, c *Client, operation, sender uuid.UUID) {
	t.Helper()
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
}

func journalStart(t *testing.T, c *Client, operation uuid.UUID) time.Time {
	t.Helper()
	var started time.Time
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT started_at FROM vector_writer_operations WHERE operation_id=$1`, operation).Scan(&started))
	return started
}

func settlementRows(t *testing.T, c *Client, operation uuid.UUID) int {
	t.Helper()
	return countRows(t, c, `SELECT count(*) FROM vector_writer_operations WHERE operation_id=$1`, operation)
}

func TestWriterSettlementWrappers(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	running, runningSender := enrollAttemptOperation(t, c)
	operation, sender := enrollAttemptOperation(t, c)
	for seq, entry := range []struct{ namespace, lsn string }{{"b", "9"}, {"a", "5"}, {"b", "4"}} {
		require.True(t, registerAttempt(t, c, operation, sender, seq+1, "pinecone", attemptStrPtr(entry.namespace)))
		require.True(t, replyAttempt(t, c, operation, sender, seq+1, "acknowledged", attemptStrPtr(entry.lsn), nil))
	}
	releaseAttemptOperation(t, c, operation, sender)

	candidates, err := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1000)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	require.Equal(t, WriterSettlementCandidate{
		OperationID: running, SenderID: runningSender, Kind: "reconcile",
		VectorStore: "pinecone", VectorTarget: attemptFixtureIndex, VectorHost: attemptFixtureHost,
		StartedAt: journalStart(t, c, running), Namespaces: []string{}, RequiredLSNs: []uint64{}, Blocking: "not_released",
	}, candidates[0], "rows come in start order with the first blocking reason")
	require.Equal(t, WriterSettlementCandidate{
		OperationID: operation, SenderID: sender, Kind: "reconcile",
		VectorStore: "pinecone", VectorTarget: attemptFixtureIndex, VectorHost: attemptFixtureHost,
		StartedAt: journalStart(t, c, operation), Namespaces: []string{"a", "b"}, RequiredLSNs: []uint64{5, 9},
	}, candidates[1], "the highest acknowledged sequence number of each namespace")
	require.Equal(t, WriterSettlementPosition{StartedAt: candidates[1].StartedAt, OperationID: operation}, candidates[1].Position())

	limited, err := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1)
	require.NoError(t, err)
	require.Len(t, limited, 1)
	require.Equal(t, running, limited[0].OperationID)
	for _, limit := range []int{0, -1} {
		none, listErr := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, limit)
		require.NoError(t, listErr)
		require.Empty(t, none)
	}
	all, err := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, int(^uint(0)>>1))
	require.NoError(t, err)
	require.Len(t, all, 2, "a limit above 1000 is capped, not rejected")

	third, _ := enrollAttemptOperation(t, c)
	var paged []uuid.UUID
	var after WriterSettlementPosition
	for range 4 {
		page, listErr := c.WriterSettlementCandidates(t.Context(), after, 1)
		require.NoError(t, listErr)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		paged = append(paged, page[0].OperationID)
		after = page[0].Position()
	}
	require.Equal(t, []uuid.UUID{running, operation, third}, paged, "each page starts after the position it is given")
	tail, err := c.WriterSettlementCandidates(t.Context(), candidates[0].Position(), 1000)
	require.NoError(t, err)
	require.Len(t, tail, 2)
	require.Equal(t, candidates[1], tail[0], "a later page carries the same evidence")

	settled, err := c.SettleWriterOperation(t.Context(), running, runningSender, attemptFixtureHost, nil)
	require.NoError(t, err)
	require.False(t, settled, "a running sender is never settled")

	for _, refused := range []struct {
		name       string
		sender     uuid.UUID
		host       string
		watermarks map[string]uint64
	}{
		{"behind", sender, attemptFixtureHost, map[string]uint64{"a": 5, "b": 8}},
		{"missing namespace", sender, attemptFixtureHost, map[string]uint64{"a": 5}},
		{"no watermarks", sender, attemptFixtureHost, nil},
		{"no host", sender, "", map[string]uint64{"a": 5, "b": 9}},
		{"other host", sender, "other-host", map[string]uint64{"a": 5, "b": 9}},
		{"other sender", uuid.New(), attemptFixtureHost, map[string]uint64{"a": 5, "b": 9}},
	} {
		t.Run(refused.name, func(t *testing.T) {
			ok, settleErr := c.SettleWriterOperation(t.Context(), operation, refused.sender, refused.host, refused.watermarks)
			require.NoError(t, settleErr)
			require.False(t, ok)
			require.Equal(t, 1, settlementRows(t, c, operation))
		})
	}

	settled, err = c.SettleWriterOperation(t.Context(), operation, sender, attemptFixtureHost,
		map[string]uint64{"a": 5, "b": 18446744073709551615})
	require.NoError(t, err)
	require.True(t, settled, "the largest watermark covers every sequence number")
	require.Zero(t, settlementRows(t, c, operation))
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operation_attempts WHERE operation_id=$1`, operation))
	settled, err = c.SettleWriterOperation(t.Context(), operation, sender, attemptFixtureHost, map[string]uint64{"a": 5, "b": 9})
	require.NoError(t, err)
	require.False(t, settled, "a settled row is gone")
	require.Equal(t, 1, settlementRows(t, c, running))
}

func TestWriterSettlementWithoutPineconeEvidence(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, operation, sender, 1, "s3", nil))
	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", nil, attemptStrPtr("REQUEST1")))
	require.True(t, registerAttempt(t, c, operation, sender, 2, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, operation, sender, 2, "rejected", nil, nil))
	releaseAttemptOperation(t, c, operation, sender)

	candidate := settlementCandidate(t, c, operation)
	require.Empty(t, candidate.Blocking)
	require.Empty(t, candidate.Namespaces, "rejected Pinecone attempts need no watermark")
	settled, err := c.SettleWriterOperation(t.Context(), operation, sender, "", nil)
	require.NoError(t, err)
	require.True(t, settled)
	require.Zero(t, settlementRows(t, c, operation))
}

func TestWriterSettlementReportsBlockingReasons(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	pending, pendingSender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, pending, pendingSender, 1, "pinecone", attemptStrPtr("ns")))
	releaseAttemptOperation(t, c, pending, pendingSender)
	missing, missingSender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, missing, missingSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, missing, missingSender, 1, "acknowledged", nil, nil))
	releaseAttemptOperation(t, c, missing, missingSender)

	for operation, want := range map[uuid.UUID]string{pending: "attempt_pending", missing: "lsn_missing"} {
		candidate := settlementCandidate(t, c, operation)
		require.Equal(t, want, candidate.Blocking)
		require.Empty(t, candidate.Namespaces)
		require.Empty(t, candidate.RequiredLSNs)
	}
}

func TestWriterSettlementUnavailable(t *testing.T) {
	t.Run("schema before migration 050", func(t *testing.T) {
		dsn := startTestDatabase(t)
		c := migrationTestClient(t, dsn)
		applyMigrationsExcept(t, c, 50, settlementPagesMigration)
		_, err := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1000)
		require.ErrorIs(t, err, ErrWriterSettlementUnavailable)
		require.ErrorContains(t, err, "vector_writer_operation_settlement_candidates is missing; apply migration 054")
		_, err = c.SettleWriterOperation(t.Context(), uuid.New(), uuid.New(), "", nil)
		require.ErrorIs(t, err, ErrWriterSettlementUnavailable)
	})

	t.Run("schema before migration 054", func(t *testing.T) {
		dsn := startTestDatabase(t)
		c := migrationTestClient(t, dsn)
		applyMigrationsExcept(t, c, settlementPagesMigration)
		grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
		operation, sender := enrollAttemptOperation(t, c)
		releaseAttemptOperation(t, c, operation, sender)
		require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operation_settlement_candidates(1000)`),
			"the single-page function of migration 050 is still there")
		_, err := c.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1000)
		require.ErrorIs(t, err, ErrWriterSettlementUnavailable)
		require.EqualError(t, err, "postgres: writer settlement is unavailable: vector_writer_operation_settlement_candidates is missing; apply migration 054")
		settled, err := c.SettleWriterOperation(t.Context(), operation, sender, "", nil)
		require.ErrorIs(t, err, ErrWriterSettlementUnavailable)
		require.False(t, settled)
		require.Equal(t, 1, settlementRows(t, c, operation))
	})

	t.Run("login without EXECUTE", func(t *testing.T) {
		c, dsn := attemptDatabase(t, true)
		operation, sender := enrollAttemptOperation(t, c)
		releaseAttemptOperation(t, c, operation, sender)
		roles := newGrantRoles(t, dsn, "writer")
		grantExec(t, c, roles.sql(`CREATE ROLE {writer} LOGIN PASSWORD 'fixture-password'`))
		writer := writerLogin(t, dsn, roles.name("writer"))

		_, err := writer.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1000)
		require.ErrorIs(t, err, ErrWriterSettlementUnavailable)
		require.ErrorContains(t, err, "EXECUTE on vector_writer_operation_settlement_candidates")
		var pgErr *pgconn.PgError
		require.NotErrorAs(t, err, &pgErr, "the privilege is checked before any call")

		grantExec(t, c, roles.sql(`GRANT EXECUTE ON FUNCTION vector_writer_operation_settlement_candidates(integer) TO {writer}`))
		_, err = writer.WriterSettlementCandidates(t.Context(), WriterSettlementPosition{}, 1000)
		require.ErrorContains(t, err, "EXECUTE on vector_writer_operation_settlement_candidates",
			"the single-page function of migration 050 is not the one a pass calls")

		grantExec(t, c, roles.sql(`GRANT EXECUTE ON FUNCTION vector_writer_operation_settlement_candidates(timestamptz,uuid,integer) TO {writer}`))
		_, err = writer.SettleWriterOperation(t.Context(), operation, sender, "", nil)
		require.ErrorIs(t, err, ErrWriterSettlementUnavailable)
		require.ErrorContains(t, err, "EXECUTE on vector_writer_operation_settle")
		require.NotErrorAs(t, err, &pgErr)
		require.Equal(t, 1, settlementRows(t, c, operation))
	})
}

func TestWriterSettlementConcurrentPasses(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, operation, sender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", attemptStrPtr("3"), nil))
	releaseAttemptOperation(t, c, operation, sender)

	const passes = 4
	results := make(chan bool, passes)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range passes {
		wg.Go(func() {
			<-start
			settled, err := c.SettleWriterOperation(t.Context(), operation, sender, attemptFixtureHost, map[string]uint64{"ns": 3})
			if err != nil {
				t.Error(err)
			}
			results <- settled
		})
	}
	close(start)
	wg.Wait()
	close(results)
	won := 0
	for settled := range results {
		if settled {
			won++
		}
	}
	require.Equal(t, 1, won, "the row lock lets exactly one pass settle")
	require.Zero(t, settlementRows(t, c, operation))
}

func TestWriterSettlementRefusedAfterListing(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, operation, sender, 1, "s3", nil))
	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", nil, nil))
	releaseAttemptOperation(t, c, operation, sender)
	require.Empty(t, settlementCandidate(t, c, operation).Blocking)

	// The row no longer belongs to the active generation once listed.
	grantExec(t, c, `UPDATE vector_writer_operations SET generation='elsewhere' WHERE operation_id=$1`, operation)
	settled, err := c.SettleWriterOperation(t.Context(), operation, sender, "", nil)
	require.NoError(t, err)
	require.False(t, settled)
	require.Equal(t, "generation_changed", settlementCandidate(t, c, operation).Blocking)
	require.Equal(t, 1, settlementRows(t, c, operation))
}
