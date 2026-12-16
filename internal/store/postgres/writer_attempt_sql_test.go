package postgres

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	attemptFixtureHost  = "pinecone-fixture-host"
	attemptFixtureIndex = "fixture-index"
	// settlementPagesMigration lists the journal after a position. It needs
	// the tables of migrations 045 and 050, so a schema without them lacks it
	// too.
	settlementPagesMigration = 54
)

func attemptStrPtr(value string) *string { return &value }

// attemptDatabase returns the owner of a migrated database whose barrier is on
// and whose corpus is bound to a Pinecone index.
func attemptDatabase(t *testing.T, bind bool, opts ...Option) (c *Client, dsn string) {
	t.Helper()
	dsn = startTestDatabase(t)
	c = migrationTestClient(t, dsn, opts...)
	require.NoError(t, c.RunMigrations(t.Context()))
	if bind {
		grantExec(t, c, `SELECT vector_bind_legacy($1,$2,$3)`, "pinecone", attemptFixtureIndex, attemptFixtureHost)
	}
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	return c, dsn
}

func enrollAttemptOperation(t *testing.T, c *Client) (operation, sender uuid.UUID) {
	t.Helper()
	operation, sender = uuid.New(), uuid.New()
	var enrolled bool
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT vector_writer_operation_begin($1,$2,$3,$4,$5,$6,$7,$8)`,
		operation, sender, LegacyGeneration, "reconcile", "scoped", "worker", 1,
		writerOperationProcessStart.Truncate(time.Microsecond)).Scan(&enrolled))
	require.True(t, enrolled)
	return operation, sender
}

func attemptSQLBool(t *testing.T, c *Client, query string, args ...any) bool {
	t.Helper()
	var result bool
	require.NoError(t, c.Pool.QueryRow(t.Context(), query, args...).Scan(&result))
	return result
}

func registerAttempt(t *testing.T, c *Client, operation, sender uuid.UUID, seq int, provider string, namespace *string) bool {
	t.Helper()
	return attemptSQLBool(t, c, `SELECT vector_writer_operation_attempt($1,$2,$3,$4,$5)`, operation, sender, seq, provider, namespace)
}

func replyAttempt(t *testing.T, c *Client, operation, sender uuid.UUID, seq int, outcome string, lsn, requestID *string) bool {
	t.Helper()
	return attemptSQLBool(t, c, `SELECT vector_writer_operation_attempt_reply($1,$2,$3,$4,$5::text::numeric,$6)`,
		operation, sender, seq, outcome, lsn, requestID)
}

func settleAttempts(t *testing.T, c *Client, operation, sender uuid.UUID, host *string, namespaces, watermarks []string) bool {
	t.Helper()
	return attemptSQLBool(t, c, `SELECT vector_writer_operation_settle($1,$2,$3,$4::text[],$5::text[]::numeric[])`,
		operation, sender, host, namespaces, watermarks)
}

type attemptCandidate struct {
	blocking   *string
	namespaces []string
	lsns       []string
}

func candidateOf(t *testing.T, c *Client, operation uuid.UUID) attemptCandidate {
	t.Helper()
	var candidate attemptCandidate
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT blocking, namespaces, namespace_lsns::text[]
		FROM vector_writer_operation_settlement_candidates(1000) WHERE operation_id=$1`, operation).
		Scan(&candidate.blocking, &candidate.namespaces, &candidate.lsns))
	return candidate
}

func requireBlocking(t *testing.T, c *Client, operation uuid.UUID, want string) {
	t.Helper()
	candidate := candidateOf(t, c, operation)
	if want == "" {
		require.Nil(t, candidate.blocking)
		return
	}
	require.NotNil(t, candidate.blocking)
	require.Equal(t, want, *candidate.blocking)
	require.Empty(t, candidate.namespaces, "blocked candidates omit watermark requirements")
	require.Empty(t, candidate.lsns, "blocked candidates never return partial or NULL sequence numbers")
}

func countRows(t *testing.T, c *Client, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, c.Pool.QueryRow(t.Context(), query, args...).Scan(&count))
	return count
}

func TestWriterAttemptMigration(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	c := migrationTestClient(t, dsn)
	applyMigrationsExcept(t, c, 50, settlementPagesMigration)
	roles := newGrantRoles(t, dsn, "reader")
	grantExec(t, c, roles.sql(`CREATE ROLE {reader} LOGIN PASSWORD 'fixture-password';
		ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO {reader};
		ALTER DEFAULT PRIVILEGES GRANT ALL ON TABLES TO {reader}`))
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)

	for _, routine := range []string{
		"vector_writer_operation_attempt(uuid,uuid,integer,text,text)",
		"vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text)",
		"vector_writer_operation_release(uuid,uuid,boolean)",
		"vector_writer_operation_release_sender(uuid)",
		"vector_writer_operation_settlement_candidates(integer)",
		"vector_writer_operation_settle(uuid,uuid,text,text[],numeric[])",
	} {
		require.True(t, attemptSQLBool(t, c, `SELECT to_regprocedure($1) IS NOT NULL`, routine), routine)
		require.False(t, attemptSQLBool(t, c, roles.sql(`SELECT has_function_privilege('{reader}', $1::regprocedure, 'EXECUTE')`), routine),
			"grants made before the migration must be revoked: %s", routine)
		require.False(t, attemptSQLBool(t, c, `SELECT has_function_privilege('public', $1::regprocedure, 'EXECUTE')`, routine), routine)
	}
	require.False(t, attemptSQLBool(t, c, roles.sql(`SELECT has_table_privilege('{reader}', 'vector_writer_operation_attempts', 'SELECT')`)))
	require.False(t, attemptSQLBool(t, c, `SELECT has_table_privilege('public', 'vector_writer_operation_attempts', 'SELECT')`))
	for _, column := range []string{"released_at", "sql_unconfirmed"} {
		require.True(t, attemptSQLBool(t, c, `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid='vector_writer_operations'::regclass
			AND attname=$1 AND NOT attisdropped)`, column), column)
	}
	// The drain triggers keep counting journal rows only.
	grantExec(t, c, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	enrollAttemptOperation(t, c)
	_, drainErr := c.Pool.Exec(ctx, `UPDATE vector_state SET writer_operations_enabled=FALSE`)
	requireSQLState(t, drainErr, "23514")
}

func TestWriterSettlementPageMigration(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	c := migrationTestClient(t, dsn)
	applyMigrationsExcept(t, c, settlementPagesMigration)
	roles := newGrantRoles(t, dsn, "reader")
	grantExec(t, c, roles.sql(`CREATE ROLE {reader} LOGIN PASSWORD 'fixture-password';
		ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO {reader};
		GRANT EXECUTE ON FUNCTION vector_writer_operation_settlement_candidates(integer) TO {reader}, PUBLIC`))
	require.NoError(t, c.RunMigrations(ctx))
	requireRecordedMigrations(t, c)

	for _, routine := range []string{
		"vector_writer_operation_settlement_candidates(integer)",
		"vector_writer_operation_settlement_candidates(timestamp with time zone,uuid,integer)",
	} {
		require.True(t, attemptSQLBool(t, c, `SELECT to_regprocedure($1) IS NOT NULL`, routine), routine)
		require.False(t, attemptSQLBool(t, c, roles.sql(`SELECT has_function_privilege('{reader}', $1::regprocedure, 'EXECUTE')`), routine),
			"grants made before the migration must be revoked: %s", routine)
		require.False(t, attemptSQLBool(t, c, `SELECT has_function_privilege('public', $1::regprocedure, 'EXECUTE')`, routine), routine)
		var definer bool
		var volatility string
		var config []string
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT prosecdef, provolatile::text, proconfig FROM pg_proc WHERE oid = $1::regprocedure`, routine).
			Scan(&definer, &volatility, &config))
		require.True(t, definer, routine)
		require.Equal(t, "s", volatility, routine)
		require.Equal(t, []string{"search_path=pg_catalog, pg_temp"}, config, routine)
	}
}

// settlementPageRow is one row of a candidates listing: its position and
// every other column as text.
type settlementPageRow struct {
	operation uuid.UUID
	started   time.Time
	evidence  string
}

const settlementPageColumns = `operation_id, concat_ws('|', sender_id, kind, vector_store, vector_target, COALESCE(vector_host, '<null>'),
	namespaces::text, namespace_lsns::text, COALESCE(blocking, '<null>'))`

func settlementPage(t *testing.T, c *Client, afterStarted *time.Time, afterOperation *uuid.UUID, limit *int) []settlementPageRow {
	t.Helper()
	rows, err := c.Pool.Query(t.Context(), `SELECT `+settlementPageColumns+`, started_at
		FROM vector_writer_operation_settlement_candidates($1::timestamptz, $2::uuid, $3::integer)`, afterStarted, afterOperation, limit)
	require.NoError(t, err)
	page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (settlementPageRow, error) {
		var r settlementPageRow
		return r, row.Scan(&r.operation, &r.evidence, &r.started)
	})
	require.NoError(t, err)
	return page
}

func TestWriterSettlementCandidatePages(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	released := func() uuid.UUID {
		operation, sender := enrollAttemptOperation(t, c)
		require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
		return operation
	}
	plain := released()
	indexed, indexedSender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, indexed, indexedSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, indexed, indexedSender, 1, "acknowledged", attemptStrPtr("7"), nil))
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, indexed, indexedSender))
	running, _ := enrollAttemptOperation(t, c)
	unconfirmed, unconfirmedSender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, unconfirmed, unconfirmedSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, unconfirmed, unconfirmedSender, 1, "unconfirmed", nil, nil))
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, unconfirmed, unconfirmedSender))
	last := released()
	// Two rows that started at the same instant are ordered by operation.
	grantExec(t, c, `UPDATE vector_writer_operations SET started_at=(SELECT started_at FROM vector_writer_operations WHERE operation_id=$1)
		WHERE operation_id=$2`, indexed, running)

	limit := func(n int) *int { return &n }
	all := settlementPage(t, c, nil, nil, limit(1000))
	require.Len(t, all, 5)
	tied := []uuid.UUID{indexed, running}
	slices.SortFunc(tied, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	require.Equal(t, []uuid.UUID{plain, tied[0], tied[1], unconfirmed, last}, []uuid.UUID{
		all[0].operation, all[1].operation, all[2].operation, all[3].operation, all[4].operation,
	}, "start order, then operation order")
	require.True(t, all[1].started.Equal(all[2].started))

	var paged []settlementPageRow
	var afterStarted *time.Time
	var afterOperation *uuid.UUID
	for range 4 {
		page := settlementPage(t, c, afterStarted, afterOperation, limit(2))
		if len(page) == 0 {
			break
		}
		require.LessOrEqual(t, len(page), 2)
		paged = append(paged, page...)
		afterStarted, afterOperation = &page[len(page)-1].started, &page[len(page)-1].operation
	}
	require.Equal(t, all, paged, "every row once, in the same order and with the same evidence")

	first := settlementPage(t, c, nil, nil, limit(2))
	require.Equal(t, all[:2], first)
	wrapper, err := c.Pool.Query(t.Context(), `SELECT `+settlementPageColumns+` FROM vector_writer_operation_settlement_candidates(2)`)
	require.NoError(t, err)
	singlePage, err := pgx.CollectRows(wrapper, func(row pgx.CollectableRow) (settlementPageRow, error) {
		var r settlementPageRow
		return r, row.Scan(&r.operation, &r.evidence)
	})
	require.NoError(t, err)
	for i := range singlePage {
		singlePage[i].started = first[i].started
	}
	require.Equal(t, first, singlePage, "the function of migration 050 returns the first page")

	// A row removed between two pages does not shift the next page.
	grantExec(t, c, `DELETE FROM vector_writer_operations WHERE operation_id=$1`, first[1].operation)
	require.Equal(t, all[2:4], settlementPage(t, c, &first[1].started, &first[1].operation, limit(2)))

	require.Equal(t, all[3:], settlementPage(t, c, &all[2].started, nil, limit(10)),
		"a position without an operation lists the rows that started later")
	for _, test := range []struct {
		limit *int
		want  int
	}{{limit(0), 0}, {limit(-5), 0}, {nil, 0}, {limit(5000), 4}} {
		require.Len(t, settlementPage(t, c, nil, nil, test.limit), test.want)
	}
}

func TestWriterAttemptConstraints(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, _ := enrollAttemptOperation(t, c)
	const insert = `INSERT INTO vector_writer_operation_attempts
		(operation_id, attempt_seq, provider, namespace, outcome, replied_at, request_lsn, request_id)
		VALUES ($1,$2,$3,$4,$5,$6::timestamptz,$7::text::numeric,$8)`
	now := attemptStrPtr(time.Now().UTC().Format(time.RFC3339Nano))
	for _, test := range []struct {
		name       string
		seq        int
		provider   string
		namespace  *string
		outcome    string
		repliedAt  *string
		lsn        *string
		requestID  *string
		wantReject bool
	}{
		{name: "wrong provider", seq: 1, provider: "gcs", outcome: "pending", wantReject: true},
		{name: "s3 namespace", seq: 2, provider: "s3", namespace: attemptStrPtr("ns"), outcome: "pending", wantReject: true},
		{name: "pinecone without namespace", seq: 3, provider: "pinecone", outcome: "pending", wantReject: true},
		{name: "namespace over 2048 bytes", seq: 4, provider: "pinecone", namespace: attemptStrPtr(strings.Repeat("n", 2049)), outcome: "pending", wantReject: true},
		{name: "lsn above uint64", seq: 5, provider: "pinecone", namespace: attemptStrPtr("ns"), outcome: "acknowledged", repliedAt: now,
			lsn: attemptStrPtr("18446744073709551616"), wantReject: true},
		{name: "negative lsn", seq: 6, provider: "pinecone", namespace: attemptStrPtr("ns"), outcome: "acknowledged", repliedAt: now,
			lsn: attemptStrPtr("-1"), wantReject: true},
		{name: "request id charset", seq: 7, provider: "s3", outcome: "acknowledged", repliedAt: now, requestID: attemptStrPtr("bad-id"), wantReject: true},
		{name: "request id too long", seq: 8, provider: "s3", outcome: "acknowledged", repliedAt: now, requestID: attemptStrPtr(strings.Repeat("A", 65)), wantReject: true},
		{name: "pending with reply time", seq: 9, provider: "s3", outcome: "pending", repliedAt: now, wantReject: true},
		{name: "reply without time", seq: 10, provider: "s3", outcome: "acknowledged", wantReject: true},
		{name: "lsn on a rejection", seq: 11, provider: "pinecone", namespace: attemptStrPtr("ns"), outcome: "rejected", repliedAt: now,
			lsn: attemptStrPtr("1"), wantReject: true},
		{name: "request id on pinecone", seq: 12, provider: "pinecone", namespace: attemptStrPtr("ns"), outcome: "acknowledged", repliedAt: now,
			requestID: attemptStrPtr("ABC"), wantReject: true},
		{name: "lsn on s3", seq: 13, provider: "s3", outcome: "acknowledged", repliedAt: now, lsn: attemptStrPtr("1"), wantReject: true},
		{name: "sequence zero", seq: 0, provider: "s3", outcome: "pending", wantReject: true},
		{name: "sequence negative", seq: -1, provider: "s3", outcome: "pending", wantReject: true},
		{name: "unknown outcome", seq: 14, provider: "s3", outcome: "settled", repliedAt: now, wantReject: true},
		{name: "largest lsn", seq: 15, provider: "pinecone", namespace: attemptStrPtr("ns"), outcome: "acknowledged", repliedAt: now,
			lsn: attemptStrPtr("18446744073709551615")},
		{name: "longest namespace", seq: 16, provider: "pinecone", namespace: attemptStrPtr(strings.Repeat("n", 2048)), outcome: "pending"},
		{name: "empty namespace", seq: 17, provider: "pinecone", namespace: attemptStrPtr(""), outcome: "pending"},
		{name: "longest request id", seq: 18, provider: "s3", outcome: "acknowledged", repliedAt: now, requestID: attemptStrPtr(strings.Repeat("a", 64))},
		{name: "sequence over one million", seq: 1000001, provider: "s3", outcome: "pending"},
		{name: "highest sequence", seq: math.MaxInt32, provider: "s3", outcome: "pending"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := c.Pool.Exec(t.Context(), insert, operation, test.seq, test.provider, test.namespace, test.outcome, test.repliedAt, test.lsn, test.requestID)
			if test.wantReject {
				requireSQLState(t, err, "23514")
				return
			}
			require.NoError(t, err)
		})
	}
	// An attempt needs its operation, and its operation takes it along.
	_, err := c.Pool.Exec(t.Context(), insert, uuid.New(), 1, "s3", nil, "pending", nil, nil, nil)
	requireSQLState(t, err, "23503")
}

func TestWriterAttemptRegistrationGuards(t *testing.T) {
	c, dsn := attemptDatabase(t, false)
	roles := newGrantRoles(t, dsn, "other")
	grantExec(t, c, roles.sql(`CREATE ROLE {other} LOGIN PASSWORD 'fixture-password';
		GRANT EXECUTE ON FUNCTION vector_writer_operation_attempt(uuid,uuid,integer,text,text) TO {other}`))
	other := writerLogin(t, dsn, roles.name("other"))
	operation, sender := enrollAttemptOperation(t, c)
	attempts := func() int { return countRows(t, c, `SELECT count(*) FROM vector_writer_operation_attempts`) }

	require.False(t, registerAttempt(t, c, operation, uuid.New(), 1, "s3", nil), "another sender")
	require.False(t, registerAttempt(t, c, uuid.New(), sender, 1, "s3", nil), "a missing operation")
	require.False(t, attemptSQLBool(t, other, `SELECT vector_writer_operation_attempt($1,$2,$3,$4,$5)`, operation, sender, 1, "s3", nil), "another session user")
	require.Zero(t, attempts())

	grantExec(t, c, `UPDATE vector_writer_operations SET generation='elsewhere' WHERE operation_id=$1`, operation)
	require.False(t, registerAttempt(t, c, operation, sender, 1, "s3", nil), "a changed generation")
	grantExec(t, c, `UPDATE vector_writer_operations SET generation=$2 WHERE operation_id=$1`, operation, LegacyGeneration)
	require.Zero(t, attempts())

	require.True(t, registerAttempt(t, c, operation, sender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, attemptSQLBool(t, c, `SELECT pending_provider FROM vector_writer_operations WHERE operation_id=$1`, operation))
	_, err := c.Pool.Exec(t.Context(), `SELECT vector_writer_operation_attempt($1,$2,$3,$4,$5)`, operation, sender, 1, "pinecone", "ns")
	requireSQLState(t, err, "23505")
	require.Equal(t, 1, attempts(), "a duplicate sequence records nothing new")

	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
	require.False(t, registerAttempt(t, c, operation, sender, 2, "s3", nil), "a released operation takes no new attempt")
	require.Equal(t, 1, attempts())
}

func TestWriterAttemptReplyMonotonic(t *testing.T) {
	c, dsn := attemptDatabase(t, false)
	roles := newGrantRoles(t, dsn, "other")
	grantExec(t, c, roles.sql(`CREATE ROLE {other} LOGIN PASSWORD 'fixture-password';
		GRANT EXECUTE ON FUNCTION vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text) TO {other}`))
	other := writerLogin(t, dsn, roles.name("other"))
	operation, sender := enrollAttemptOperation(t, c)
	for seq := 1; seq <= 4; seq++ {
		require.True(t, registerAttempt(t, c, operation, sender, seq, "pinecone", attemptStrPtr("ns")))
	}
	require.False(t, replyAttempt(t, c, operation, sender, 1, "pending", nil, nil), "pending is not a reply")
	require.False(t, replyAttempt(t, c, operation, sender, 1, "settled", nil, nil), "an unknown outcome")
	require.False(t, replyAttempt(t, c, operation, uuid.New(), 1, "rejected", nil, nil), "another sender")
	require.False(t, attemptSQLBool(t, other, `SELECT vector_writer_operation_attempt_reply($1,$2,$3,$4,$5::text::numeric,$6)`,
		operation, sender, 1, "rejected", nil, nil), "another session user")
	require.False(t, replyAttempt(t, c, uuid.New(), sender, 1, "rejected", nil, nil), "a missing operation")
	require.False(t, replyAttempt(t, c, operation, sender, 99, "rejected", nil, nil), "a missing attempt")

	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", attemptStrPtr("42"), nil))
	require.False(t, replyAttempt(t, c, operation, sender, 1, "rejected", nil, nil), "a second reply")
	require.False(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", attemptStrPtr("43"), nil), "a second acknowledgement")
	var outcome, lsn string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT outcome, request_lsn::text FROM vector_writer_operation_attempts
		WHERE operation_id=$1 AND attempt_seq=1`, operation).Scan(&outcome, &lsn))
	require.Equal(t, "acknowledged", outcome)
	require.Equal(t, "42", lsn)

	require.True(t, replyAttempt(t, c, operation, sender, 2, "unconfirmed", nil, nil))
	require.False(t, replyAttempt(t, c, operation, sender, 2, "acknowledged", attemptStrPtr("1"), nil), "unconfirmed is final")
	// A reply that violates a table rule is an error, not a recorded reply.
	_, err := c.Pool.Exec(t.Context(), `SELECT vector_writer_operation_attempt_reply($1,$2,$3,$4,$5::text::numeric,$6)`,
		operation, sender, 3, "rejected", "5", nil)
	requireSQLState(t, err, "23514")
	require.Equal(t, 2, countRows(t, c, `SELECT count(*) FROM vector_writer_operation_attempts
		WHERE operation_id=$1 AND outcome='pending'`, operation))
	// Replies are still accepted after release, because a late reply only adds evidence.
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
	require.True(t, replyAttempt(t, c, operation, sender, 4, "rejected", nil, nil))
}

func TestWriterSettlementCandidateReasons(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	pinecone := func() (uuid.UUID, uuid.UUID) { return enrollAttemptOperation(t, c) }
	release := func(operation, sender uuid.UUID) {
		require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
	}

	running, _ := pinecone()
	requireBlocking(t, c, running, "not_released")

	untouched, untouchedSender := pinecone()
	release(untouched, untouchedSender)
	requireBlocking(t, c, untouched, "")

	legacy, legacySender := pinecone()
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_mark($1,$2)`, legacy, legacySender))
	release(legacy, legacySender)
	requireBlocking(t, c, legacy, "attempts_unrecorded")

	pending, pendingSender := pinecone()
	require.True(t, registerAttempt(t, c, pending, pendingSender, 1, "pinecone", attemptStrPtr("ns")))
	release(pending, pendingSender)
	requireBlocking(t, c, pending, "attempt_pending")

	unconfirmed, unconfirmedSender := pinecone()
	require.True(t, registerAttempt(t, c, unconfirmed, unconfirmedSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, unconfirmed, unconfirmedSender, 1, "unconfirmed", nil, nil))
	release(unconfirmed, unconfirmedSender)
	requireBlocking(t, c, unconfirmed, "attempt_unconfirmed")

	missing, missingSender := pinecone()
	require.True(t, registerAttempt(t, c, missing, missingSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, missing, missingSender, 1, "acknowledged", nil, nil))
	release(missing, missingSender)
	requireBlocking(t, c, missing, "lsn_missing")
	require.False(t, settleAttempts(t, c, missing, missingSender, attemptStrPtr(attemptFixtureHost), []string{"ns"}, []string{"1"}))

	// Blocked rows with a mix of NULL and recorded sequence numbers must never
	// emit NULL elements or partial watermarks, regardless of which reason blocks them.
	missingMixed, missingMixedSender := pinecone()
	require.True(t, registerAttempt(t, c, missingMixed, missingMixedSender, 1, "pinecone", attemptStrPtr("a")))
	require.True(t, replyAttempt(t, c, missingMixed, missingMixedSender, 1, "acknowledged", nil, nil))
	require.True(t, registerAttempt(t, c, missingMixed, missingMixedSender, 2, "pinecone", attemptStrPtr("a")))
	require.True(t, replyAttempt(t, c, missingMixed, missingMixedSender, 2, "acknowledged", attemptStrPtr("5"), nil))
	require.True(t, registerAttempt(t, c, missingMixed, missingMixedSender, 3, "pinecone", attemptStrPtr("b")))
	require.True(t, replyAttempt(t, c, missingMixed, missingMixedSender, 3, "acknowledged", attemptStrPtr("7"), nil))
	release(missingMixed, missingMixedSender)
	requireBlocking(t, c, missingMixed, "lsn_missing")
	require.False(t, settleAttempts(t, c, missingMixed, missingMixedSender, attemptStrPtr(attemptFixtureHost), []string{"a", "b"}, []string{"5", "7"}))

	runningMissing, runningMissingSender := pinecone()
	require.True(t, registerAttempt(t, c, runningMissing, runningMissingSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, runningMissing, runningMissingSender, 1, "acknowledged", nil, nil))
	require.True(t, registerAttempt(t, c, runningMissing, runningMissingSender, 2, "pinecone", attemptStrPtr("other")))
	require.True(t, replyAttempt(t, c, runningMissing, runningMissingSender, 2, "acknowledged", attemptStrPtr("9"), nil))
	requireBlocking(t, c, runningMissing, "not_released")

	pendingMissing, pendingMissingSender := pinecone()
	require.True(t, registerAttempt(t, c, pendingMissing, pendingMissingSender, 1, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, pendingMissing, pendingMissingSender, 1, "acknowledged", nil, nil))
	require.True(t, registerAttempt(t, c, pendingMissing, pendingMissingSender, 2, "pinecone", attemptStrPtr("ns")))
	release(pendingMissing, pendingMissingSender)
	requireBlocking(t, c, pendingMissing, "attempt_pending")

	lost, lostSender := pinecone()
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,true)`, lost, lostSender))
	requireBlocking(t, c, lost, "sql_unconfirmed")

	changed, changedSender := pinecone()
	release(changed, changedSender)
	grantExec(t, c, `UPDATE vector_writer_operations SET generation='elsewhere' WHERE operation_id=$1`, changed)
	requireBlocking(t, c, changed, "generation_changed")

	covered, coveredSender := pinecone()
	for seq, entry := range []struct{ namespace, lsn string }{{"b", "7"}, {"a", "3"}, {"b", "9"}, {"a", "2"}} {
		require.True(t, registerAttempt(t, c, covered, coveredSender, seq+1, "pinecone", attemptStrPtr(entry.namespace)))
		require.True(t, replyAttempt(t, c, covered, coveredSender, seq+1, "acknowledged", attemptStrPtr(entry.lsn), nil))
	}
	require.True(t, registerAttempt(t, c, covered, coveredSender, 5, "s3", nil))
	require.True(t, replyAttempt(t, c, covered, coveredSender, 5, "acknowledged", nil, attemptStrPtr("ABC123")))
	require.True(t, registerAttempt(t, c, covered, coveredSender, 6, "pinecone", attemptStrPtr("c")))
	require.True(t, replyAttempt(t, c, covered, coveredSender, 6, "rejected", nil, nil))
	release(covered, coveredSender)
	candidate := candidateOf(t, c, covered)
	require.Nil(t, candidate.blocking)
	require.Equal(t, []string{"a", "b"}, candidate.namespaces, "each acknowledged namespace once; rejections add none")
	require.Equal(t, []string{"3", "9"}, candidate.lsns, "the highest acknowledged sequence number of each namespace")

	var listed int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM vector_writer_operation_settlement_candidates(3)`).Scan(&listed))
	require.Equal(t, 3, listed, "the limit bounds the listing")
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM vector_writer_operation_settlement_candidates(-5)`).Scan(&listed))
	require.Zero(t, listed)
}

func TestWriterSettleRechecksInSQL(t *testing.T) {
	c, _ := attemptDatabase(t, true)
	operation, sender := enrollAttemptOperation(t, c)
	for seq, entry := range []struct{ namespace, lsn string }{{"a", "10"}, {"b", "20"}} {
		require.True(t, registerAttempt(t, c, operation, sender, seq+1, "pinecone", attemptStrPtr(entry.namespace)))
		require.True(t, replyAttempt(t, c, operation, sender, seq+1, "acknowledged", attemptStrPtr(entry.lsn), nil))
	}
	host := attemptStrPtr(attemptFixtureHost)
	require.False(t, settleAttempts(t, c, operation, sender, host, []string{"a", "b"}, []string{"10", "20"}), "a running sender")
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))

	for _, test := range []struct {
		name       string
		sender     uuid.UUID
		host       *string
		namespaces []string
		marks      []string
	}{
		{name: "another sender", sender: uuid.New(), host: host, namespaces: []string{"a", "b"}, marks: []string{"10", "20"}},
		{name: "lower watermark", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10", "19"}},
		{name: "omitted namespace", sender: sender, host: host, namespaces: []string{"a"}, marks: []string{"10"}},
		{name: "mismatched arrays", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10"}},
		{name: "null arrays", sender: sender, host: host},
		{name: "null watermark", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10", ""}},
		{name: "nan watermark", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10", "NaN"}},
		{name: "infinity watermark", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10", "Infinity"}},
		{name: "above uint64 watermark", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10", "18446744073709551616"}},
		{name: "fractional watermark", sender: sender, host: host, namespaces: []string{"a", "b"}, marks: []string{"10", "20.5"}},
		{name: "watermark of another namespace", sender: sender, host: host, namespaces: []string{"a", "c"}, marks: []string{"10", "20"}},
		{name: "missing host", sender: sender, namespaces: []string{"a", "b"}, marks: []string{"10", "20"}},
		{name: "empty host", sender: sender, host: attemptStrPtr(""), namespaces: []string{"a", "b"}, marks: []string{"10", "20"}},
		{name: "other host", sender: sender, host: attemptStrPtr("other-host"), namespaces: []string{"a", "b"}, marks: []string{"10", "20"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			marks := test.marks
			var args []any
			if marks == nil {
				args = []any{operation, test.sender, test.host, test.namespaces, nil}
			} else {
				args = []any{operation, test.sender, test.host, test.namespaces, nullableWatermarks(marks)}
			}
			require.False(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_settle($1,$2,$3,$4::text[],$5::text[]::numeric[])`, args...))
			require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations WHERE operation_id=$1`, operation))
		})
	}

	// Settlement needs the snapshot of a fresh statement after the row lock.
	tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SELECT 1`)
	require.NoError(t, err)
	var settled bool
	err = tx.QueryRow(t.Context(), `SELECT vector_writer_operation_settle($1,$2,$3,$4::text[],$5::text[]::numeric[])`,
		operation, sender, host, []string{"a", "b"}, []string{"10", "20"}).Scan(&settled)
	requireSQLState(t, err, "25000")
	require.NoError(t, tx.Rollback(t.Context()))

	require.True(t, settleAttempts(t, c, operation, sender, host, []string{"a", "b"}, []string{"10", "25"}), "a higher watermark is enough")
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operations WHERE operation_id=$1`, operation))
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operation_attempts WHERE operation_id=$1`, operation), "the cascade removes the attempts")
	require.False(t, settleAttempts(t, c, operation, sender, host, []string{"a", "b"}, []string{"10", "20"}), "a settled row is gone")
}

func nullableWatermarks(values []string) []*string {
	result := make([]*string, len(values))
	for i, value := range values {
		if value != "" {
			result[i] = attemptStrPtr(value)
		}
	}
	return result
}

func TestWriterSettleWithoutPineconeEvidenceNeedsNoWatermark(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, operation, sender, 1, "s3", nil))
	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", nil, attemptStrPtr("ABC")))
	require.True(t, registerAttempt(t, c, operation, sender, 2, "pinecone", attemptStrPtr("ns")))
	require.True(t, replyAttempt(t, c, operation, sender, 2, "rejected", nil, nil))
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
	require.True(t, settleAttempts(t, c, operation, sender, nil, nil, nil))
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
}

func TestWriterSettlementKeepsSQLUnconfirmed(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,true)`, operation, sender))
	require.False(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender), "release happens once")
	require.True(t, attemptSQLBool(t, c, `SELECT sql_unconfirmed FROM vector_writer_operations WHERE operation_id=$1`, operation))
	require.False(t, settleAttempts(t, c, operation, sender, nil, nil, nil))
	require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
}

func TestWriterSettlementGenerationGuard(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_release($1,$2,false)`, operation, sender))
	grantExec(t, c, `UPDATE vector_writer_operations SET generation='elsewhere' WHERE operation_id=$1`, operation)
	require.False(t, settleAttempts(t, c, operation, sender, nil, nil, nil))
	grantExec(t, c, `UPDATE vector_writer_operations SET generation=$2 WHERE operation_id=$1`, operation, LegacyGeneration)
	require.True(t, settleAttempts(t, c, operation, sender, nil, nil, nil))
}

func TestWriterSettlementSkipsRunningSender(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, operation, sender, 1, "s3", nil))
	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", nil, nil))
	requireBlocking(t, c, operation, "not_released")
	require.False(t, settleAttempts(t, c, operation, sender, nil, nil, nil), "every attempt covered, still running")
	require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
}

func TestWriterSettlementAfterReleaseSender(t *testing.T) {
	c, dsn := attemptDatabase(t, false)
	roles := newGrantRoles(t, dsn, "other")
	grantExec(t, c, roles.sql(`CREATE ROLE {other} LOGIN PASSWORD 'fixture-password'`))
	other := writerLogin(t, dsn, roles.name("other"))
	first, sender := enrollAttemptOperation(t, c)
	second := uuid.New()
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_begin($1,$2,$3,$4,$5,$6,$7,$8)`,
		second, sender, LegacyGeneration, "delete", "document", "worker", 1, writerOperationProcessStart.Truncate(time.Microsecond)))
	bystander, bystanderSender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, first, sender, 1, "s3", nil))
	require.True(t, replyAttempt(t, c, first, sender, 1, "acknowledged", nil, nil))

	_, err := other.Pool.Exec(t.Context(), `SELECT vector_writer_operation_release_sender($1)`, sender)
	requireSQLState(t, err, "42501")
	var released int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT vector_writer_operation_release_sender($1)`, sender).Scan(&released))
	require.Equal(t, 2, released)
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT vector_writer_operation_release_sender($1)`, sender).Scan(&released))
	require.Zero(t, released, "only unreleased rows count")
	requireBlocking(t, c, bystander, "not_released")

	require.True(t, settleAttempts(t, c, first, sender, nil, nil, nil))
	require.True(t, settleAttempts(t, c, second, sender, nil, nil, nil))
	require.False(t, settleAttempts(t, c, bystander, bystanderSender, nil, nil, nil))
	require.Equal(t, 1, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
}

func TestWriterAttemptSerializesWithRelease(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, sender := enrollAttemptOperation(t, c)
	observer := c.Pool
	tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	var released int
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT vector_writer_operation_release_sender($1)`, sender).Scan(&released))
	require.Equal(t, 1, released)

	registered := make(chan bool, 1)
	go func() {
		var ok bool
		_ = observer.QueryRow(context.Background(), `SELECT vector_writer_operation_attempt($1,$2,1,'s3',NULL)`, operation, sender).Scan(&ok)
		registered <- ok
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := observer.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
			AND wait_event_type='Lock' AND query LIKE '%vector_writer_operation_attempt(%')`).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 25*time.Millisecond, "the attempt waits for the operation row")
	select {
	case <-registered:
		t.Fatal("the attempt did not wait for the release")
	default:
	}
	require.NoError(t, tx.Commit(t.Context()))
	require.False(t, <-registered, "an attempt after the release finds no open row, so it is not sent")
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operation_attempts`))
}

func TestWriterAttemptsRollbackFinish(t *testing.T) {
	c, _ := attemptDatabase(t, false)
	operation, sender := enrollAttemptOperation(t, c)
	require.True(t, registerAttempt(t, c, operation, sender, 1, "s3", nil))
	require.True(t, replyAttempt(t, c, operation, sender, 1, "acknowledged", nil, nil))
	require.True(t, registerAttempt(t, c, operation, sender, 2, "pinecone", attemptStrPtr("ns")))
	// A binary that predates the attempt journal finishes with the original function.
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_finish($1,$2)`, operation, sender))
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operations`))
	require.Zero(t, countRows(t, c, `SELECT count(*) FROM vector_writer_operation_attempts`), "the cascade removes the evidence with the row")
	// A row the earlier binary left stays for the manual procedure.
	left, leftSender := enrollAttemptOperation(t, c)
	require.True(t, attemptSQLBool(t, c, `SELECT vector_writer_operation_mark($1,$2)`, left, leftSender))
	requireBlocking(t, c, left, "not_released")
	require.False(t, settleAttempts(t, c, left, leftSender, nil, nil, nil))
}
