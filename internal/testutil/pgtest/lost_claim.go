package pgtest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// commitLock is the advisory lock that a held commit waits for.
const commitLock = 7_301_224

// stepLimit ends a test whose next step never comes. No result depends on it.
const stepLimit = 30 * time.Second

// LostClaim is a claim that PostgreSQL stores and whose answer does not arrive.
type LostClaim struct {
	Run    func(context.Context) error
	Again  func(context.Context) error // The same work with another client, on the free row.
	Table  string
	Key    string // The column that names the row.
	Row    string // The value of Key in the claimed row.
	Column string // The column of the token.
	Expire string // Optional. Ends the time limit of the row $1 once the claim is stored.
}

func (l LostClaim) token(t *testing.T, pool *pgxpool.Pool) (stored *string) {
	t.Helper()
	query := fmt.Sprintf(`SELECT %s::text FROM %s WHERE %s=$1`, l.Column, l.Table, l.Key)
	if err := pool.QueryRow(t.Context(), query, l.Row).Scan(&stored); !errors.Is(err, pgx.ErrNoRows) {
		require.NoError(t, err)
	}
	return stored
}

// RequireCleared ends the claim after its token was stored and before its answer, and checks that the row is free and that
// the work succeeds then. With taken, another one has the row by then and keeps it.
func (l LostClaim) RequireCleared(t *testing.T, pool *pgxpool.Pool, answer *HeldAnswer, taken bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- l.Run(ctx) }()
	select {
	case <-answer.Sent():
	case err := <-ended:
		t.Fatalf("the claim ended before its answer: %v", err)
	}
	waitUntil(t, "the claim was not stored", func() bool { return l.token(t, pool) != nil })
	var want *string
	if taken {
		other := uuid.NewString()
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`UPDATE %s SET %s=$2 WHERE %s=$1`, l.Table, l.Column, l.Key), l.Row, other)
		require.NoError(t, err)
		want = &other
	}
	if l.Expire != "" {
		_, err := pool.Exec(t.Context(), l.Expire, l.Row)
		require.NoError(t, err)
	}
	cancel()
	answer.releaseWithin(stepLimit) // The caller has ended, so its client gives up.
	require.ErrorIs(t, <-ended, context.Canceled)
	require.Equal(t, want, l.token(t, pool))
	if !taken {
		require.NoError(t, l.Again(t.Context()))
	}
}

// RequireClearedAfterCommit ends the claim while its commit still runs, and lets the commit end only when the clearing
// waits for it or has ended without waiting. The row must be free after both, and the work must succeed then. The client of
// Run must be configured with KeepCommits.
func (l LostClaim) RequireClearedAfterCommit(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	holder, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer func() {
		_, _ = holder.Exec(context.WithoutCancel(t.Context()), `SELECT pg_advisory_unlock_all()`)
		holder.Release()
	}()
	exec := func(query string, args ...any) {
		t.Helper()
		_, execErr := holder.Exec(t.Context(), query, args...)
		require.NoError(t, execErr)
	}
	exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS hold_commit ON %[1]s;
		CREATE OR REPLACE FUNCTION hold_commit() RETURNS trigger LANGUAGE plpgsql AS
			'BEGIN PERFORM pg_advisory_xact_lock_shared(%[3]d); RETURN NULL; END';
		CREATE CONSTRAINT TRIGGER hold_commit AFTER INSERT OR UPDATE ON %[1]s DEFERRABLE INITIALLY DEFERRED
			FOR EACH ROW WHEN (NEW.%[2]s IS NOT NULL) EXECUTE FUNCTION hold_commit()`, l.Table, l.Column, commitLock))
	exec(`SELECT pg_advisory_lock($1)`, commitLock)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- l.Run(ctx) }()
	var runErr error
	ended := false
	hasEnded := func() bool {
		select {
		case runErr = <-result:
			ended = true
		default:
		}
		return ended
	}
	var commit int32 // The process whose commit is held.
	waitUntil(t, "the claim did not reach its commit", func() bool {
		require.False(t, hasEnded(), "the claim ended before its commit: %v", runErr)
		scanErr := holder.QueryRow(t.Context(), `SELECT pid FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objid=$1
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, commitLock).Scan(&commit)
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			require.NoError(t, scanErr)
		}
		return scanErr == nil
	})
	require.Nil(t, l.token(t, pool), "the claim is not visible before its commit ends")
	cancel()
	waitUntil(t, "the clearing neither ended nor waited for the commit", func() bool {
		var waits bool
		require.NoError(t, holder.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, commit).Scan(&waits))
		return waits || hasEnded()
	})
	exec(`SELECT pg_advisory_unlock($1)`, commitLock)
	if !ended {
		runErr = <-result
	}
	require.ErrorIs(t, runErr, context.Canceled)
	exec(`SELECT pg_advisory_lock($1)`, commitLock) // The commit holds the lock until it has ended.
	exec(`SELECT pg_advisory_unlock($1)`, commitLock)
	require.Nil(t, l.token(t, pool), "the claim stays after its commit")
	require.NoError(t, l.Again(t.Context()))
}

func waitUntil(t *testing.T, failure string, reached func() bool) {
	t.Helper()
	for limit := time.Now().Add(stepLimit); !reached(); time.Sleep(time.Millisecond) {
		require.True(t, time.Now().Before(limit), failure)
	}
}

type noCancelAddress struct{ net.Addr }

func (noCancelAddress) String() string { return "no cancel request" }

type noCancelConn struct{ net.Conn }

func (c noCancelConn) RemoteAddr() net.Addr { return noCancelAddress{c.Conn.RemoteAddr()} }

// KeepCommits makes a client that gives up send no cancel request. PostgreSQL ignores one late in a commit, but would
// still end a commit that RequireClearedAfterCommit holds.
func KeepCommits(config *pgxpool.Config) {
	dial := config.ConnConfig.DialFunc
	config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == (noCancelAddress{}).String() {
			return nil, errors.New("no cancel request is sent")
		}
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return noCancelConn{c}, nil
	}
}
