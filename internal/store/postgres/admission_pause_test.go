package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testPause fails fast when the lock is busy and leaves work enough time.
var testPause = admissionPause{wait: 200 * time.Millisecond, step: 5 * time.Millisecond, hold: 10 * time.Second, grace: time.Second}

// admissionLocks counts the sessions that hold the admission lock or queue for it.
func admissionLocks(ctx context.Context, t require.TestingT, c *Client, granted bool) (count int) {
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
		WHERE locktype='advisory' AND granted=$3 AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND classid::bigint=$1 AND objid::bigint=$2 AND objsubid=1`,
		(ingestAdmissionLock>>32)&0xffffffff, ingestAdmissionLock&0xffffffff, granted).Scan(&count))
	return count
}

// waitForFreeze returns when a freeze has the admission lock and waits for a writer.
func waitForFreeze(ctx context.Context, t *testing.T, c *Client) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var waiting bool
		assert.NoError(collect, c.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid)) > 0 AND query LIKE '%vector_state%FOR UPDATE%')`).Scan(&waiting))
		assert.True(collect, waiting)
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, admissionLocks(ctx, t, c, true))
}

func TestAdmissionPauseLetsAWaitingFreezeWin(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	acquired, err := c.AcquireWriter(ctx)
	require.NoError(t, err)
	release := sync.OnceFunc(acquired)
	defer release()
	frozen := make(chan error, 1)
	go func() { frozen <- c.FreezeWriters(ctx, "g2") }()
	waitForFreeze(ctx, t, c)

	err = c.withAdmissionPaused(ctx, testPause, func(context.Context) error {
		t.Error("the freeze has the admission lock")
		return nil
	})
	require.ErrorIs(t, err, ErrAdmissionBusy)
	require.ErrorContains(t, err, "run the command again after the freeze")
	release()
	require.NoError(t, <-frozen)
}

func TestAdmissionPauseBeforeAFreeze(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	acquired, err := c.AcquireWriter(ctx)
	require.NoError(t, err)
	release := sync.OnceFunc(acquired)
	defer release()
	frozen := make(chan error, 1)
	require.NoError(t, c.withAdmissionPaused(ctx, testPause, func(ctx context.Context) error {
		go func() { frozen <- c.FreezeWriters(context.WithoutCancel(ctx), "g2") }()
		waitForAdvisoryKey(ctx, t, c, ingestAdmissionLock)
		return nil
	}))
	// The freeze is next in the queue, so the command cannot take the lock again.
	waitForFreeze(ctx, t, c)
	require.ErrorIs(t, c.withAdmissionPaused(ctx, testPause, func(context.Context) error { return nil }), ErrAdmissionBusy)
	release()
	require.NoError(t, <-frozen)
}

func TestAdmissionPauseNeverQueues(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	holder, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
	_, err = holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock)
	require.NoError(t, err)

	limits := testPause
	limits.wait = 10 * time.Second
	paused := make(chan error, 1)
	go func() { paused <- c.withAdmissionPaused(ctx, limits, func(context.Context) error { return nil }) }()
	for range 50 {
		require.Zero(t, admissionLocks(ctx, t, c, false), "a queued request would hold back uploads")
	}
	select {
	case err := <-paused:
		t.Fatalf("the pause ended while the lock was held: %v", err)
	default:
	}
	require.NoError(t, holder.Commit(ctx))
	require.NoError(t, <-paused)
}

// The lock is free between uploads until they use all of its time. Two clients with a
// break of 20 ms stay below that on a slow machine too.
func TestAdmissionPauseFindsATurnBetweenUploads(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var uploads atomic.Int64
	var clients sync.WaitGroup
	for client := range 2 {
		clients.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				req := jobsRequest(fmt.Sprintf("upload %d of client %d", i, client))
				req.MaxPending = 1 << 20
				if _, err := c.AcceptDocument(ctx, req); err != nil {
					if ctx.Err() == nil {
						t.Errorf("upload: %v", err)
					}
					return
				}
				uploads.Add(1)
				select {
				case <-ctx.Done():
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
	}
	var longest time.Duration
	for range 20 {
		start := time.Now()
		require.NoError(t, c.WithAdmissionPaused(ctx, func(context.Context) error {
			longest = max(longest, time.Since(start))
			return nil
		}))
	}
	stop()
	clients.Wait()
	t.Logf("20 pauses between %d uploads, longest wait %s", uploads.Load(), longest)
	require.Positive(t, uploads.Load())
}

func TestAdmissionPausesOfTwoCommands(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	limits := testPause
	limits.wait = 10 * time.Second
	var active, overlaps atomic.Int32
	var commands sync.WaitGroup
	for range 2 {
		commands.Go(func() {
			for range 10 {
				assert.NoError(t, c.withAdmissionPaused(t.Context(), limits, func(ctx context.Context) error {
					if active.Add(1) > 1 {
						overlaps.Add(1)
					}
					defer active.Add(-1)
					assert.Equal(t, 1, admissionLocks(ctx, t, c, true))
					return nil
				}))
			}
		})
	}
	commands.Wait()
	require.Zero(t, overlaps.Load())
	require.Zero(t, admissionLocks(t.Context(), t, c, true))
}

func TestAdmissionPauseReportsALostSession(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	err := c.withAdmissionPaused(t.Context(), testPause, func(ctx context.Context) error {
		// The tests share a server, and others hold the same lock in their own databases.
		if _, killErr := c.Pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype='advisory' AND granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND objid::bigint=$1`,
			ingestAdmissionLock&0xffffffff); killErr != nil {
			return killErr
		}
		assert.EventuallyWithT(t, func(collect *assert.CollectT) { assert.Zero(collect, admissionLocks(ctx, t, c, true)) }, 5*time.Second, 10*time.Millisecond)
		return nil
	})
	require.ErrorContains(t, err, "admission was not paused until the end")
}

func TestAdmissionPauseEndsWithoutItsClient(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	limits := testPause
	limits.hold, limits.grace = 100*time.Millisecond, 100*time.Millisecond
	// The work ignores its context, as a client does that no longer answers.
	err := c.withAdmissionPaused(t.Context(), limits, func(ctx context.Context) error {
		observer := context.WithoutCancel(ctx)
		assert.EventuallyWithT(t, func(collect *assert.CollectT) { assert.Zero(collect, admissionLocks(observer, t, c, true)) }, 5*time.Second, 10*time.Millisecond)
		return nil
	})
	require.ErrorContains(t, err, "admission was not paused until the end")
}

func TestAdmissionPauseLimitsTheWork(t *testing.T) {
	require.Equal(t, 6*time.Second, maintenancePause.hold+maintenancePause.grace, "the guide names this limit")
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	limits := testPause
	limits.hold = 50 * time.Millisecond
	err := c.withAdmissionPaused(t.Context(), limits, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "did not end within 50ms")
	require.Zero(t, admissionLocks(t.Context(), t, c, true))

	failed := errors.New("delete refused")
	require.Equal(t, failed, c.withAdmissionPaused(t.Context(), testPause, func(context.Context) error { return failed }))
	require.Zero(t, admissionLocks(t.Context(), t, c, true))

	// The lock is free at once, also when the caller has given up.
	callerCtx, giveUp := context.WithCancel(t.Context())
	require.ErrorIs(t, c.withAdmissionPaused(callerCtx, testPause, func(ctx context.Context) error {
		giveUp()
		return ctx.Err()
	}), context.Canceled)
	require.Zero(t, admissionLocks(t.Context(), t, c, true))
	result, err := c.AcceptDocument(t.Context(), jobsRequest("after the pause"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, result.Outcome)
}
