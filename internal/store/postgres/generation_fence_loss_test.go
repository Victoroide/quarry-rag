package postgres

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const fenceLossDigest = "digest-loss"

// fenceLossEnv is the state a row prepares for the call it faults.
type fenceLossEnv struct {
	owner      *Client
	generation string
	// epoch is the freeze epoch of the active generation, for cleanup rows.
	epoch time.Time
	// writes counts the callbacks that Write dispatched.
	writes *atomic.Int32
}

// fenceLossRow loses the response of one statement of one fence or ledger method.
type fenceLossRow struct {
	name   string
	method string
	// fault is the statement whose response is lost, matched exactly or as a prefix.
	fault  string
	prefix bool
	// freeze freezes writers for the generation. verified also records a verification.
	freeze, verified bool
	// active fences the active generation, bound to a Pinecone target and frozen for itself.
	active bool
	// stateLock expects the lost session to hold the vector_state row lock.
	stateLock bool
	call      func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error
	check     func(t *testing.T, env fenceLossEnv)
}

const (
	cleanupTarget = "corpus"
	cleanupHost   = "corpus-host"
)

func fenceLossRows() []fenceLossRow {
	ids := []string{"00000000000040008000000000000001", "00000000000040008000000000000002"}
	ledger := func(call func(ctx context.Context, l GenerationLedger, generation string) error) func(context.Context, fenceLossEnv, *GenerationFence) error {
		return func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error {
			return call(ctx, fence.Ledger(), env.generation)
		}
	}
	write := func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error {
		return fence.Write(ctx, func() error {
			env.writes.Add(1)
			return nil
		})
	}
	// Fence statements name the schema the writer gate resolves to.
	corpus := quotedSchema("public") + "."
	return []fenceLossRow{
		{
			name: "activate begin", method: "GenerationFence.Activate", fault: "begin isolation level", prefix: true,
			freeze: true, verified: true,
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				return fence.Activate(ctx, fenceLossDigest, 0)
			},
			check: func(t *testing.T, env fenceLossEnv) {
				state, err := env.owner.VectorState(t.Context())
				require.NoError(t, err)
				require.Equal(t, LegacyGeneration, state.Active, "a lost BEGIN means the activation did not happen")
			},
		},
		{
			name: "begin verification", method: "GenerationFence.BeginVerification", fault: "SELECT active_generation, frozen", prefix: true,
			freeze: true, stateLock: true,
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				_, err := fence.BeginVerification(ctx)
				return err
			},
		},
		{
			name: "record verification", method: "GenerationFence.RecordVerification", fault: "UPDATE " + corpus + "vector_generations SET state='verified'", prefix: true,
			freeze: true, stateLock: true,
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				return fence.RecordVerification(ctx, time.Time{}, fenceLossDigest, json.RawMessage(`{"passed":true}`))
			},
		},
		{
			name: "active cleanup batch", method: "GenerationFence.ActiveCleanupBatch", fault: "SELECT active_cleanup_ids", prefix: true,
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				_, err := fence.ActiveCleanupBatch(ctx, time.Now())
				return err
			},
		},
		{
			name: "clear active cleanup", method: "GenerationFence.ClearActiveCleanup", fault: "UPDATE " + corpus + "vector_state SET active_cleanup_ids=NULL", prefix: true,
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				return fence.ClearActiveCleanup(ctx, time.Now(), uuid.New(), ids, uuid.New())
			},
		},
		{
			name: "require acknowledged", method: "GenerationFence.RequireAcknowledged", fault: "SELECT name, store, target", prefix: true,
			call: func(ctx context.Context, _ fenceLossEnv, fence *GenerationFence) error {
				return fence.RequireAcknowledged(ctx, uuid.Nil)
			},
		},
		{
			name: "write record", method: "GenerationFence.Write", fault: "UPDATE " + corpus + "vector_generations\n SET pending_write=TRUE", prefix: true,
			call: write,
			check: func(t *testing.T, env fenceLossEnv) {
				require.Zero(t, env.writes.Load(), "the write must not be dispatched without its journal record")
			},
		},
		{
			name: "write acknowledge", method: "GenerationFence.Write", fault: "UPDATE " + corpus + "vector_generations SET pending_write=FALSE", prefix: true,
			call: write,
			check: func(t *testing.T, env fenceLossEnv) {
				require.EqualValues(t, 1, env.writes.Load())
			},
		},
		{
			name: "ledger checkpoints", method: "GenerationLedger.GenerationCheckpoints", fault: "SELECT document_id::text, source_revision", prefix: true,
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.GenerationCheckpoints(ctx, generation, []string{uuid.NewString()})
				return err
			}),
		},
		{
			name: "ledger begin document", method: "GenerationLedger.BeginGenerationDocument", fault: "begin",
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.BeginGenerationDocument(ctx, generation, uuid.NewString(), []string{"chunk-1"})
				return err
			}),
		},
		{
			name: "ledger complete document", method: "GenerationLedger.CompleteGenerationDocument", fault: "begin",
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				return l.CompleteGenerationDocument(ctx, generation, uuid.NewString(), "revision-1", uuid.NewString(), []string{"chunk-1"}, 1, 1)
			}),
		},
		{
			name: "ledger reopen documents", method: "GenerationLedger.ReopenGenerationDocuments", fault: "UPDATE vector_generation_documents SET source_revision=''", prefix: true,
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.ReopenGenerationDocuments(ctx, generation, []string{uuid.NewString()})
				return err
			}),
		},
		{
			name: "ledger orphaned", method: "GenerationLedger.OrphanedGenerationDocuments", fault: "SELECT l.document_id::text", prefix: true,
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.OrphanedGenerationDocuments(ctx, generation, 10)
				return err
			}),
		},
		{
			name: "ledger has orphaned", method: "GenerationLedger.HasOrphanedGenerationDocuments", fault: "SELECT EXISTS(SELECT 1 FROM vector_generation_documents", prefix: true,
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.HasOrphanedGenerationDocuments(ctx, generation)
				return err
			}),
		},
		{
			name: "ledger count orphaned", method: "GenerationLedger.CountOrphanedGenerationDocuments", fault: "SELECT count(*) FROM vector_generation_documents", prefix: true,
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.CountOrphanedGenerationDocuments(ctx, generation)
				return err
			}),
		},
		{
			name: "ledger count missing", method: "GenerationLedger.CountMissingGenerationDocuments", fault: "SELECT count(*) FROM documents d WHERE", prefix: true,
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				_, err := l.CountMissingGenerationDocuments(ctx, generation)
				return err
			}),
		},
		{
			name: "ledger forget", method: "GenerationLedger.ForgetGenerationDocument", fault: "begin",
			call: ledger(func(ctx context.Context, l GenerationLedger, generation string) error {
				return l.ForgetGenerationDocument(ctx, generation, uuid.NewString())
			}),
		},
		// The reservation pins the legacy binding, so it runs after every row that registers a generation.
		{
			name: "reserve active cleanup", method: "GenerationFence.ReserveActiveCleanup", fault: "UPDATE " + corpus + "vector_state SET active_cleanup_ids", prefix: true,
			active: true, stateLock: true,
			call: func(ctx context.Context, env fenceLossEnv, fence *GenerationFence) error {
				_, err := fence.ReserveActiveCleanup(ctx, env.epoch, cleanupTarget, cleanupHost, generationProfile(), ids, uuid.New())
				return err
			},
		},
	}
}

// fenceLossExempt lists the exported methods that need no fault row: Close is
// the cleanup itself and Ledger only hands out the session.
var fenceLossExempt = []string{"GenerationFence.Close", "GenerationFence.Ledger"}

func TestGenerationFenceLossCoverage(t *testing.T) {
	covered := map[string]bool{}
	for _, row := range fenceLossRows() {
		covered[row.method] = true
	}
	for _, exempt := range fenceLossExempt {
		covered[exempt] = true
	}
	var exported []string
	for _, typ := range []reflect.Type{reflect.TypeFor[*GenerationFence](), reflect.TypeFor[GenerationLedger]()} {
		name := typ.Name()
		if typ.Kind() == reflect.Pointer {
			name = typ.Elem().Name()
		}
		for i := range typ.NumMethod() {
			exported = append(exported, name+"."+typ.Method(i).Name)
		}
	}
	for _, method := range exported {
		require.True(t, covered[method], "%s needs a lost-session fault row in fenceLossRows", method)
	}
	for method := range covered {
		require.Contains(t, exported, method, "a fault row names a method that does not exist")
	}
	require.NotEmpty(t, exported)
}

func TestEndLostSessionIgnoresNilConnection(t *testing.T) {
	require.NotPanics(t, func() { endLostSession(nil) })
	require.Nil(t, GenerationLedger{}.session, "a ledger on the pool owns no session to end")
}

// assertVectorStateLock checks whether another session holds the vector_state
// row lock. A held lock is polled, because the server may still be executing
// the statement that takes it when the client starts waiting for the response.
func assertVectorStateLock(ctx context.Context, t *testing.T, owner *Client, held bool) {
	t.Helper()
	locked := func() (bool, error) {
		var sentinel int
		err := owner.Pool.QueryRow(ctx, `SELECT 1 FROM vector_state WHERE singleton FOR UPDATE NOWAIT`).Scan(&sentinel)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return true, nil
		}
		return false, err
	}
	if !held {
		got, err := locked()
		require.NoError(t, err)
		require.False(t, got, "the vector_state row lock must be free")
		return
	}
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.Eventually(t, func() bool {
		got, err := locked()
		return err == nil && got
	}, time.Until(deadline), 10*time.Millisecond, "the lost session must hold the vector_state row lock")
}

// prepareFenceLossState registers the generation a row fences and, as the row
// asks, freezes writers for it. It starts from an unfrozen system.
func prepareFenceLossState(t *testing.T, env *fenceLossEnv, freeze, verified, active bool) {
	t.Helper()
	ctx := t.Context()
	owner := env.owner
	require.NoError(t, owner.ThawWriters(ctx))
	switch {
	case active:
		state, err := owner.VectorState(ctx)
		require.NoError(t, err)
		if state.LegacyStore == "" {
			require.NoError(t, owner.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", cleanupTarget, cleanupHost, generationProfile()))
		}
		require.NoError(t, owner.FreezeWriters(ctx, LegacyGeneration))
		state, err = owner.VectorState(ctx)
		require.NoError(t, err)
		require.NotNil(t, state.FrozenAt)
		env.epoch = *state.FrozenAt
		return
	default:
		_, err := owner.RegisterGeneration(ctx, stagingGeneration(env.generation))
		require.NoError(t, err)
	}
	if freeze {
		require.NoError(t, owner.FreezeWriters(ctx, env.generation))
	}
	if verified {
		require.NoError(t, owner.RecordVerification(ctx, env.generation, fenceLossDigest, json.RawMessage(`{"passed":true}`)))
	}
}

// runFenceLossRow loses one response on the fence session and requires the
// method to end the session before it returns.
func runFenceLossRow(t *testing.T, dsn string, owner *Client, secure *tls.Config, index int, row fenceLossRow, opts ...Option) {
	t.Helper()
	env := fenceLossEnv{owner: owner, generation: fmt.Sprintf("gl%02d", index), writes: new(atomic.Int32)}
	prepareFenceLossState(t, &env, row.freeze, row.verified, row.active)
	fenceName := env.generation
	if row.active {
		fenceName = LegacyGeneration
	}

	socket, trace := activationFaultFixture(t, row.fault, activationLoseRead)
	trace.faultPrefix = row.prefix
	client := activationFaultClient(t, dsn, trace, secure, opts...)
	fence := openActivationFence(context.WithValue(t.Context(), activationSocketKey{}, socket), t, client, fenceName)
	pid := fence.conn.PgConn().PID()
	if secure != nil {
		transport, ok := fence.conn.PgConn().Conn().(*tls.Conn)
		require.True(t, ok)
		require.Same(t, socket, transport.NetConn())
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- row.call(ctx, env, fence)
	}()
	t.Cleanup(func() {
		// A failed assertion must still release the transport and join the
		// call before the fence cleanup touches the connection.
		socket.stopWatchdog()
		_ = socket.Close()
		<-done
		if fence.conn.IsClosed() {
			<-fence.conn.PgConn().CleanupDone()
		}
	})

	started := awaitActivationSocket(t, socket)
	observerCtx, stopObserver := context.WithDeadline(t.Context(), started.Add(3*time.Second))
	defer stopObserver()
	require.Equal(t, 1, activationAdvisoryLocks(observerCtx, t, owner, pid))
	if row.stateLock {
		assertVectorStateLock(observerCtx, t, owner, true)
	}
	close(socket.releaseRead)

	callErr := activationResult(t, result, started.Add(5*time.Second))
	require.Error(t, callErr)
	if row.method == "GenerationFence.BeginVerification" || row.method == "GenerationFence.RecordVerification" {
		require.NotErrorIs(t, callErr, ErrGenerationCommitUnconfirmed)
	}
	assertActivationSocketClosed(t, socket, fence)
	// pgx's cancel dial is still parked, so only the method itself can have
	// ended the session at this point.
	awaitActivationBackendExit(t, owner, pid, started.Add(6*time.Second))
	require.Zero(t, activationAdvisoryLocks(ctx, t, owner, pid))
	next, err := owner.FenceGeneration(ctx, fenceName)
	require.NoError(t, err, "another session acquires the fence before Close runs")
	next.Close(ctx)
	assertVectorStateLock(ctx, t, owner, false)

	fence.Close(ctx)
	fence.Close(ctx)
	require.NotContains(t, trace.controls(), "unlock", "Close must not send a statement on a lost session")
	if secure != nil {
		require.Zero(t, socket.laterWrites.Load(), "TLS disposal wrote to the underlying transport")
	}
	if row.check != nil {
		row.check(t, env)
	}
}

func TestGenerationFenceEndsLostSession(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))
	require.Nil(t, owner.session, "the pool ledger never discards pool connections")

	for i, row := range fenceLossRows() {
		t.Run(row.name, func(t *testing.T) {
			runFenceLossRow(t, dsn, owner, nil, i, row)
		})
	}
}

func TestGenerationFenceEndsLostSessionTLS(t *testing.T) {
	dsn, secure := activationTLSDatabase(t)
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))

	for i, row := range fenceLossRows() {
		if row.name != "activate begin" {
			continue
		}
		t.Run(row.name, func(t *testing.T) {
			runFenceLossRow(t, dsn, owner, secure, i, row)
		})
	}
}

func TestGenerationFenceEndsLostSessionWithReindexRole(t *testing.T) {
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))
	_, role := provisionReindexRole(t, owner)
	grantExec(t, owner, replaceReindexRole(readPublishedReindexGrantBlocks(t).base, role, ""))
	asRole := func(cfg *pgxpool.Config) {
		cfg.ConnConfig.User = role
		cfg.ConnConfig.Password = "fixture-password"
	}

	for i, row := range fenceLossRows() {
		if row.name != "begin verification" {
			continue
		}
		t.Run(row.name, func(t *testing.T) {
			runFenceLossRow(t, dsn, owner, nil, i, row, asRole)
		})
	}
}

func TestGenerationFenceRefusalKeepsSession(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	ctx := t.Context()
	require.NoError(t, owner.RunMigrations(ctx))
	const name = "gl_refusal"
	_, err := owner.RegisterGeneration(ctx, stagingGeneration(name))
	require.NoError(t, err)
	require.NoError(t, owner.FreezeWriters(ctx, "gl_other"))

	fence, err := owner.FenceGeneration(ctx, name)
	require.NoError(t, err)
	t.Cleanup(func() { fence.Close(context.WithoutCancel(ctx)) })
	pid := fence.conn.PgConn().PID()

	want := fmt.Sprintf(`postgres: writers are frozen for generation "gl_other", not %q`, name)
	require.EqualError(t, fence.RecordVerification(ctx, time.Time{}, fenceLossDigest, json.RawMessage(`{}`)), want)
	_, err = fence.BeginVerification(ctx)
	require.EqualError(t, err, want)
	require.EqualError(t, fence.Activate(ctx, fenceLossDigest, 0), want)
	require.False(t, fence.conn.IsClosed(), "a refusal keeps the healthy fence session")
	endLostSession(fence.conn)
	require.False(t, fence.conn.IsClosed())

	require.NoError(t, fence.RequireAcknowledged(ctx, uuid.Nil))
	require.Same(t, fence.conn, fence.Ledger().session)
	require.Equal(t, pid, fence.conn.PgConn().PID())
	var answer int
	require.NoError(t, fence.conn.QueryRow(ctx, `SELECT 1`).Scan(&answer))
	_, err = owner.FenceGeneration(ctx, name)
	require.ErrorContains(t, err, "another operation owns")
	require.Equal(t, 1, activationAdvisoryLocks(ctx, t, owner, pid))
	assertVectorStateLock(ctx, t, owner, false)
}

func TestFenceLossRowsAreUnique(t *testing.T) {
	var names []string
	for _, row := range fenceLossRows() {
		require.False(t, slices.Contains(names, row.name), row.name)
		names = append(names, row.name)
	}
}
