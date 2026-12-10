package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fenceStallRow refuses a call after it holds its locks, then stalls the ROLLBACK.
type fenceStallRow struct {
	name string
	// timeout is the deadline of the rollback the method owns.
	timeout time.Duration
	// active fences the active generation, bound to a Pinecone target and frozen for itself.
	active bool
	// prepare brings the system to the state that makes the call refuse.
	prepare func(t *testing.T, env *fenceLossEnv)
	call    func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error
	// stateLock expects the refused call to hold the vector_state row lock.
	stateLock bool
}

func fenceStallRows() []fenceStallRow {
	ids := []string{"00000000000040008000000000000001", "00000000000040008000000000000002"}
	return []fenceStallRow{
		{
			name: "begin verification", timeout: generationFenceRollbackTimeout, stateLock: true,
			prepare: func(t *testing.T, env *fenceLossEnv) { prepareFenceLossState(t, env, false, false, false) },
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				_, err := fence.BeginVerification(ctx)
				return err
			},
		},
		{
			name: "record verification", timeout: generationFenceRollbackTimeout, stateLock: true,
			prepare: func(t *testing.T, env *fenceLossEnv) {
				prepareFenceLossState(t, env, false, false, false)
				require.NoError(t, env.owner.FreezeWriters(t.Context(), "gl_other"))
			},
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				return fence.RecordVerification(ctx, time.Time{}, fenceLossDigest, json.RawMessage(`{"passed":true}`))
			},
		},
		{
			name: "reserve active cleanup", timeout: generationFenceRollbackTimeout, stateLock: true, active: true,
			prepare: func(t *testing.T, env *fenceLossEnv) { prepareFenceLossState(t, env, false, false, true) },
			call: func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error {
				// The reservation updates the singleton, then the binding check refuses the host.
				_, err := fence.ReserveActiveCleanup(ctx, env.epoch, cleanupTarget, "other-host", generationProfile(), ids, uuid.New())
				return err
			},
		},
		{
			name: "ledger begin document", timeout: 5 * time.Second,
			prepare: func(t *testing.T, env *fenceLossEnv) {
				// An unregistered generation makes the write guard refuse after BEGIN.
				require.NoError(t, env.owner.ThawWriters(t.Context()))
			},
			call: func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error {
				_, err := fence.Ledger().BeginGenerationDocument(ctx, env.generation, uuid.NewString(), []string{"chunk-1"})
				return err
			},
		},
	}
}

type fenceStallMode struct {
	name   string
	fault  activationFaultMode
	cancel bool
}

// runFenceStall refuses the call on a healthy fence to learn its error, then
// repeats it on a fence whose ROLLBACK never completes.
func runFenceStall(t *testing.T, dsn string, owner *Client, index int, row fenceStallRow, mode fenceStallMode) {
	t.Helper()
	env := fenceLossEnv{owner: owner, generation: fmt.Sprintf("gs%02d", index), writes: new(atomic.Int32)}
	row.prepare(t, &env)
	fenceName := env.generation
	if row.active {
		fenceName = LegacyGeneration
	}
	callCtx := context.WithValue(t.Context(), activationValueKey{}, "sentinel")

	healthy, err := owner.FenceGeneration(callCtx, fenceName)
	require.NoError(t, err)
	refusal := row.call(callCtx, env, healthy)
	require.Error(t, refusal)
	require.False(t, healthy.conn.IsClosed(), "a refusal keeps the healthy fence session")
	healthy.Close(callCtx)

	socket, trace := activationFaultFixture(t, "rollback", mode.fault)
	client := activationFaultClient(t, dsn, trace, nil)
	fence := openActivationFence(context.WithValue(t.Context(), activationSocketKey{}, socket), t, client, fenceName)
	pid := fence.conn.PgConn().PID()
	ctx, cancel := context.WithTimeout(callCtx, 20*time.Second)
	defer cancel()
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- row.call(ctx, env, fence)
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
	observerCtx, stopObserver := context.WithDeadline(t.Context(), started.Add(time.Second))
	defer stopObserver()
	require.Equal(t, 1, activationAdvisoryLocks(observerCtx, t, owner, pid))
	if row.stateLock && mode.fault == activationBlockWrite {
		// The ROLLBACK never reached the server, so the refused call still holds the singleton.
		assertVectorStateLock(observerCtx, t, owner, true)
	}
	if mode.cancel {
		// The rollback owns its deadline, so a canceled caller cannot shorten or lengthen it.
		cancel()
	}

	err = activationResult(t, result, started.Add(row.timeout+time.Second))
	require.EqualError(t, err, refusal.Error())
	assertRollbackContextWithin(callCtx, t, trace, row.timeout)
	require.Error(t, trace.query(t, "rollback").err)
	assertActivationSocketClosed(t, socket, fence)
	awaitActivationBackendExit(t, owner, pid, started.Add(row.timeout+2*time.Second))
	require.Zero(t, activationAdvisoryLocks(t.Context(), t, owner, pid))
	assertVectorStateLock(t.Context(), t, owner, false)
	next, err := owner.FenceGeneration(t.Context(), fenceName)
	require.NoError(t, err, "another session acquires the fence before Close runs")
	next.Close(t.Context())

	fence.Close(t.Context())
	fence.Close(t.Context())
	require.NotContains(t, trace.controls(), "unlock")
}

func TestGenerationFenceRollbackDeadlineDiscardsSession(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))

	modes := []fenceStallMode{
		{name: "request stalled", fault: activationBlockWrite},
		{name: "response stalled", fault: activationBlockRead},
		{name: "canceled parent", fault: activationBlockWrite, cancel: true},
	}
	for i, row := range fenceStallRows() {
		for _, mode := range modes {
			if row.timeout > generationFenceRollbackTimeout && mode.fault == activationBlockRead {
				continue
			}
			t.Run(row.name+"/"+mode.name, func(t *testing.T) {
				runFenceStall(t, dsn, owner, i, row, mode)
			})
		}
	}
}
