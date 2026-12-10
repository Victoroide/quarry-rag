package postgres

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// vectorStateRollbackLimit is the bound rollbackFencedWriterTx applies to pool
// transactions that lock the vector_state row without the admission lock.
const vectorStateRollbackLimit = admissionRollbackLimit

func runVectorStateRollbackCase(t *testing.T, openDB func(*testing.T, pgx.QueryTracer) (*Client, *pgx.Conn, context.Context), tc admissionRollbackCase) {
	t.Helper()
	releaseTrace := &ingestPoolReleaseTracer{}
	c, observer, ctx := openDB(t, releaseTrace)
	if tc.prepare != nil {
		tc.prepare(ctx, t, c)
	}
	before := tc.state(ctx, t, observer)

	var got error
	runCanceledRollbackWithin(ctx, t, c, observer, releaseTrace, vectorStateRollbackLimit, tc.statement, func(lockCtx context.Context) {
		requireIngestAdmissionLock(lockCtx, t, observer, false)
		requireVectorStateRowLock(lockCtx, t, observer, tc.stateLockHeld)
	}, func(opCtx context.Context) error {
		got = tc.call(opCtx, c)
		return got
	})
	require.ErrorContains(t, got, tc.prefix)

	requireIngestAdmissionLock(ctx, t, observer, false)
	requireVectorStateRowLock(ctx, t, observer, false)
	require.Equal(t, before, tc.state(ctx, t, observer), "the failed call leaves no fixture or vector state change behind")
	tc.retry(ctx, t, c)
}

func fixtureDeletionAfterGateCase(t *testing.T) admissionRollbackCase {
	fixtureID, receipt, incarnation := fixtureShapedID(), uuid.NewString(), uuid.NewString()
	sweep := func(context.Context) error {
		t.Error("sweep callback must not run when canceled before locking the fixture")
		return nil
	}
	return admissionRollbackCase{
		name:          "fixture deletion after the gate",
		statement:     `SELECT active_document_id IS NULL, vector_identity FROM evaluation_fixtures`,
		prefix:        "context canceled",
		stateLockHeld: true,
		prepare:       func(ctx context.Context, t *testing.T, c *Client) { require.NoError(t, c.WritersOpen(ctx)) },
		call: func(ctx context.Context, c *Client) error {
			_, err := c.DeleteEvaluationFixture(ctx, fixtureID, receipt, incarnation, "postgres", sweep)
			return err
		},
		state: func(ctx context.Context, t *testing.T, observer *pgx.Conn) string {
			return scalarState(ctx, t, observer, `SELECT COALESCE((SELECT to_jsonb(f)::text FROM evaluation_fixtures f WHERE document_id=$1),'absent')
				|| (SELECT to_jsonb(s)::text FROM vector_state s)`, fixtureID)
		},
		retry: func(ctx context.Context, t *testing.T, c *Client) {
			status, err := c.DeleteEvaluationFixture(ctx, fixtureID, receipt, incarnation, "postgres", sweep)
			require.NoError(t, err)
			require.Equal(t, domain.FixtureBorrowed, status)
		},
	}
}

func fixtureDeletionAfterSweepCase() admissionRollbackCase {
	var f admittedFixture
	var sweeps atomic.Int32
	return admissionRollbackCase{
		name:          "fixture deletion after the sweep",
		statement:     `UPDATE evaluation_fixtures SET active_document_id=NULL`,
		prefix:        "context canceled",
		stateLockHeld: true,
		prepare: func(ctx context.Context, t *testing.T, c *Client) {
			require.NoError(t, c.WritersOpen(ctx))
			f = admitFixtureContext(ctx, t, c, "pinecone:bound")
		},
		call: func(ctx context.Context, c *Client) error {
			_, err := c.DeleteEvaluationFixture(ctx, f.id, f.receipt, f.incarnation, "pinecone:bound", func(context.Context) error {
				sweeps.Add(1)
				return nil
			})
			return err
		},
		state: func(ctx context.Context, t *testing.T, observer *pgx.Conn) string {
			return scalarState(ctx, t, observer, `SELECT COALESCE((SELECT to_jsonb(f)::text FROM evaluation_fixtures f WHERE document_id=$1),'absent')
				|| COALESCE((SELECT to_jsonb(d)::text FROM documents d WHERE id=$1),'absent')
				|| (SELECT to_jsonb(s)::text FROM vector_state s)`, f.id)
		},
		retry: func(ctx context.Context, t *testing.T, c *Client) {
			require.Equal(t, int32(1), sweeps.Load())
			require.Equal(t, domain.FixtureDeleted, deleteFixtureContext(ctx, t, c, f, "pinecone:bound"))
		},
	}
}

func vectorStateRollbackCases(t *testing.T) []admissionRollbackCase {
	return []admissionRollbackCase{
		fixtureDeletionAfterGateCase(t),
		fixtureDeletionAfterSweepCase(),
	}
}

func TestVectorStateRollbackDeadline(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range vectorStateRollbackCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			runVectorStateRollbackCase(t, ingestRollbackDatabase, tc)
		})
	}
}

func waitForVectorStateLockWaiter(ctx context.Context, t *testing.T, observer *pgx.Conn, waiterPID uint32, freezeDone <-chan struct{}, freezeErrCh <-chan error) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		require.NoError(t, observer.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1
			FROM pg_locks waiting
			WHERE waiting.pid = $1
			  AND NOT waiting.granted
			  AND (
				waiting.relation = 'vector_state'::regclass
				OR (
					waiting.locktype IN ('transactionid', 'virtualxid')
					AND EXISTS (
						SELECT 1
						FROM pg_locks held
						WHERE held.pid = waiting.pid
						  AND held.granted
						  AND held.relation = 'vector_state'::regclass
						  AND (held.locktype = 'tuple' OR held.mode = 'RowShareLock')
					)
				)
			  )
		)`, waiterPID).Scan(&waiting))
		if waiting {
			return
		}
		select {
		case <-freezeDone:
			t.Fatalf("freeze returned before waiting on vector_state: %v", <-freezeErrCh)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("freeze did not wait on vector_state before the watchdog")
		}
	}
}

func TestVectorStateRollbackReleasesFreeze(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range []struct {
		name string
		make func(*testing.T) admissionRollbackCase
	}{
		{name: "fixture deletion", make: fixtureDeletionAfterGateCase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := tc.make(t)
			releaseTrace := &ingestPoolReleaseTracer{}
			c, observer, ctx := ingestRollbackDatabase(t, releaseTrace)
			if op.prepare != nil {
				op.prepare(ctx, t, c)
			}

			other, err := NewClient(ctx, c.Pool.Config().ConnString(), configureIngestRollbackPool)
			require.NoError(t, err)
			t.Cleanup(other.Pool.Close)
			var freezePID uint32
			require.NoError(t, other.Pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&freezePID))
			require.NotEqual(t, observer.PgConn().PID(), freezePID)

			freezeCtx, cancelFreeze := context.WithTimeout(ctx, 15*time.Second)
			freezeDone := make(chan struct{})
			freezeErrCh := make(chan error, 1)
			freezeStarted := false
			defer func() {
				cancelFreeze()
				if freezeStarted {
					<-freezeDone
				}
			}()

			var rollbackReleaseStart time.Time
			var got error
			runCanceledRollbackWithin(ctx, t, c, observer, releaseTrace, vectorStateRollbackLimit, op.statement, func(lockCtx context.Context) {
				requireIngestAdmissionLock(lockCtx, t, observer, false)
				requireVectorStateRowLock(lockCtx, t, observer, true)
				freezeStarted = true
				go func() {
					defer close(freezeDone)
					freezeErrCh <- other.FreezeWriters(freezeCtx, "g2")
				}()
				waitForVectorStateLockWaiter(lockCtx, t, observer, freezePID, freezeDone, freezeErrCh)
				rollbackReleaseStart = time.Now()
			}, func(opCtx context.Context) error {
				got = op.call(opCtx, c)
				return got
			})
			require.ErrorContains(t, got, op.prefix)

			select {
			case <-freezeDone:
			default:
				timer := time.NewTimer(time.Until(rollbackReleaseStart.Add(vectorStateRollbackLimit + 3*time.Second)))
				defer timer.Stop()
				select {
				case <-freezeDone:
				case <-timer.C:
					t.Fatalf("freeze did not complete within %s of starting rollback", vectorStateRollbackLimit+3*time.Second)
				}
			}
			require.NoError(t, <-freezeErrCh)
			state, err := other.VectorState(ctx)
			require.NoError(t, err)
			require.True(t, state.Frozen)
			require.Equal(t, "g2", state.FreezeGeneration)
			require.NoError(t, other.ThawWriters(ctx))
			requireVectorStateRowLock(ctx, t, observer, false)
		})
	}
}

func TestVectorStateRollbackOnRefusal(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range []struct {
		name  string
		setup func(context.Context, *testing.T, *Client) func(context.Context, *testing.T)
	}{
		{
			name: "fixture wrong store",
			setup: func(ctx context.Context, t *testing.T, c *Client) func(context.Context, *testing.T) {
				f := admitFixtureContext(ctx, t, c, "pinecone:bound")
				return func(opCtx context.Context, t *testing.T) {
					status, err := c.DeleteEvaluationFixture(opCtx, f.id, f.receipt, f.incarnation, "postgres", func(context.Context) error {
						t.Error("sweep callback must not run on wrong store")
						return nil
					})
					require.NoError(t, err)
					require.Equal(t, domain.FixtureWrongStore, status)
				}
			},
		},
		{
			name: "unknown fixture",
			setup: func(_ context.Context, _ *testing.T, c *Client) func(context.Context, *testing.T) {
				return func(opCtx context.Context, t *testing.T) {
					status, err := c.DeleteEvaluationFixture(opCtx, fixtureShapedID(), uuid.NewString(), uuid.NewString(), "postgres", func(context.Context) error {
						t.Error("sweep callback must not run for an unknown fixture")
						return nil
					})
					require.NoError(t, err)
					require.Equal(t, domain.FixtureBorrowed, status)
				}
			},
		},
		{
			name: "fixture deletion while frozen",
			setup: func(ctx context.Context, t *testing.T, c *Client) func(context.Context, *testing.T) {
				require.NoError(t, c.FreezeWriters(ctx, "g2"))
				return func(opCtx context.Context, t *testing.T) {
					status, err := c.DeleteEvaluationFixture(opCtx, fixtureShapedID(), uuid.NewString(), uuid.NewString(), "postgres", func(context.Context) error {
						t.Error("sweep callback must not run while writers are frozen")
						return nil
					})
					require.Empty(t, status)
					require.ErrorIs(t, err, domain.ErrWritersFrozen)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
			refused := tc.setup(ctx, t, c)

			trace := &ingestTxTrace{}
			opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
			refused(opCtx, t)
			requirePromptRollbackWithin(opCtx, t, c, observer, trace, vectorStateRollbackLimit)
			require.Zero(t, trace.commits)
			requireVectorStateRowLock(ctx, t, observer, false)
		})
	}
}

func TestVectorStateRollbackSkipsFailedBegin(t *testing.T) {
	parallelDatabaseTest(t)
	c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
	for _, tc := range []struct {
		name string
		call func(context.Context, *testing.T, *Client) error
	}{
		{
			name: "fixture deletion",
			call: func(opCtx context.Context, t *testing.T, c *Client) error {
				_, err := c.DeleteEvaluationFixture(opCtx, fixtureShapedID(), uuid.NewString(), uuid.NewString(), "postgres", func(context.Context) error {
					t.Error("sweep callback must not run when begin fails")
					return nil
				})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &ingestTxTrace{}
			canceled, cancel := context.WithCancel(context.WithValue(ctx, ingestTraceKey{}, trace))
			cancel()
			require.ErrorIs(t, tc.call(canceled, t, c), context.Canceled)
			require.Empty(t, trace.rollbacks)
			require.Zero(t, trace.commits)
			require.Zero(t, c.Pool.Stat().AcquiredConns())
			requireVectorStateRowLock(ctx, t, observer, false)
		})
	}
}
