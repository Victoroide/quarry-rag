package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const heldReleaseWatchdog = 20 * time.Second

// heldReleasePause is carried by the context of a guarded held release. Its
// tracer records every statement the release sends and, once the configured
// transaction begins, holds the release before that transaction's first
// statement. The transactions of one release begin in a fixed order: the
// writer guard, the claim and the finalization.
type heldReleasePauseKey struct{}

const (
	heldReleaseNeverPause = 0
	heldReleaseClaimBegin = 2
	heldReleaseFinalBegin = 3
)

type heldReleaseStatement struct {
	pid uint32
	sql string
}

type heldReleasePause struct {
	stage    int
	watchdog context.Context
	paused   chan uint32
	resume   chan struct{}
	once     sync.Once

	mu         sync.Mutex
	begins     int
	armed      bool
	armedPID   uint32
	statements []heldReleaseStatement
}

func newHeldReleasePause(watchdog context.Context, stage int) *heldReleasePause {
	return &heldReleasePause{stage: stage, watchdog: watchdog, paused: make(chan uint32, 1), resume: make(chan struct{})}
}

func (p *heldReleasePause) resumeRelease() { p.once.Do(func() { close(p.resume) }) }

// guardPID is the backend of the first traced transaction, the writer guard.
func (p *heldReleasePause) guardPID(t *testing.T) uint32 {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.NotEmpty(t, p.statements)
	require.True(t, strings.HasPrefix(p.statements[0].sql, "begin"), p.statements[0].sql)
	return p.statements[0].pid
}

func (p *heldReleasePause) statementsOutside(pid uint32) []heldReleaseStatement {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []heldReleaseStatement
	for _, statement := range p.statements {
		if statement.pid != pid {
			out = append(out, statement)
		}
	}
	return out
}

func (p *heldReleasePause) requireNoAdmissionLock(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, statement := range p.statements {
		require.NotContains(t, statement.sql, "pg_advisory_xact_lock", "pid %d", statement.pid)
	}
}

type heldReleasePauseTracer struct{}

func (heldReleasePauseTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	p, ok := ctx.Value(heldReleasePauseKey{}).(*heldReleasePause)
	if !ok {
		return ctx
	}
	pid := conn.PgConn().PID()
	p.mu.Lock()
	p.statements = append(p.statements, heldReleaseStatement{pid: pid, sql: data.SQL})
	pause := false
	switch {
	case strings.HasPrefix(data.SQL, "begin"):
		p.begins++
		if p.begins == p.stage {
			p.armed, p.armedPID = true, pid
		}
	case p.armed && pid == p.armedPID:
		p.armed, pause = false, true
	}
	p.mu.Unlock()
	if !pause {
		return ctx
	}
	select {
	case p.paused <- pid:
	case <-p.watchdog.Done():
		return ctx
	}
	select {
	case <-p.resume:
	case <-p.watchdog.Done():
	}
	return ctx
}

func (heldReleasePauseTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// heldReleaseCalls records which provider stubs ran.
type heldReleaseCalls struct {
	mu    sync.Mutex
	names []string
}

func (c *heldReleaseCalls) add(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names = append(c.names, name)
}

func (c *heldReleaseCalls) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.names...)
}

func (c *heldReleaseCalls) stub(name string) func(context.Context, string) error {
	return func(context.Context, string) error {
		c.add(name)
		return nil
	}
}

func (c *heldReleaseCalls) revisionStub() func(context.Context, string, string) error {
	return func(context.Context, string, string) error {
		c.add("revision")
		return nil
	}
}

// heldReleaseCountingOps accepts every receipt shape that targets the
// retired-index and records each provider call.
func heldReleaseCountingOps(calls *heldReleaseCalls) domain.DeleteOperations {
	return domain.DeleteOperations{
		VectorIndex: "retired-index", SourceBucket: "originals",
		LegacyNamespace: calls.stub("namespace"), LegacyVectors: calls.stub("vectors"),
		RevisionVectors: calls.revisionStub(), Source: calls.stub("source"),
	}
}

type heldReleaseReceipt struct {
	kind, mode                 string
	index, source, memoryOwner string
	step                       int
	finalized, released        bool
}

func insertHeldReleaseReceipt(t *testing.T, c *Client, r heldReleaseReceipt) (id domain.DocumentID, incarnation string) {
	t.Helper()
	id, incarnation = domain.DocumentID(uuid.NewString()), uuid.NewString()
	var bucket *string
	if r.source != "" {
		bucket = nullable("originals")
	}
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO document_deletions
		(document_id,incarnation,kind,vector_mode,vector_index,source_key,source_bucket,memory_owner,step,held,finalized)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8::uuid,$9,$10,$11)`,
		string(id), incarnation, r.kind, r.mode, nullable(r.index), nullable(r.source), bucket, nullable(r.memoryOwner), r.step, !r.released, r.finalized)
	require.NoError(t, err)
	return id, incarnation
}

// heldReleaseRoute is one way a receipt reaches a held release.
type heldReleaseRoute struct {
	name  string
	build func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations)
	want  []string
}

func heldReleaseRoutes() []heldReleaseRoute {
	return []heldReleaseRoute{
		{
			name: "ordinary legacy hold",
			build: func(t *testing.T, c *Client, _ *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				id, incarnation := insertHeldReleaseReceipt(t, c, heldReleaseReceipt{kind: "quarantine", mode: legacyVectors, index: "idx", step: stepDone, finalized: true})
				return id, incarnation, domain.DeleteOperations{VectorIndex: "idx"}
			},
		},
		{
			name: "ordinary revision hold",
			build: func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				id, incarnation := insertHeldReleaseReceipt(t, c, heldReleaseReceipt{kind: "quarantine", mode: revisionVectors, index: "idx", step: stepDone, finalized: true})
				return id, incarnation, domain.DeleteOperations{VectorIndex: "idx", RevisionVectors: calls.revisionStub()}
			},
			want: []string{"revision"},
		},
		{
			name: "unfinished legacy reservation with pending source",
			build: func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				id, incarnation := insertHeldReleaseReceipt(t, c, heldReleaseReceipt{
					kind: "legacy_reservation", mode: legacyVectors, index: "retired-index", source: "source/" + uuid.NewString(), step: stepSource,
				})
				return id, incarnation, domain.DeleteOperations{VectorIndex: "retired-index", SourceBucket: "originals", Source: calls.stub("source")}
			},
			want: []string{"source"},
		},
		{
			name: "terminated offline memory reservation",
			build: func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				owner := uuid.NewString()
				id, incarnation := insertHeldReleaseReceipt(t, c, heldReleaseReceipt{
					kind: "legacy_reservation", mode: memoryVectors, memoryOwner: owner, source: "source/" + uuid.NewString(), step: stepSource,
				})
				return id, incarnation, domain.DeleteOperations{
					ConfirmedOfflineOwnerTerminated: true, MemoryOwner: owner, SourceBucket: "originals", Source: calls.stub("source"),
				}
			},
			want: []string{"source"},
		},
		{
			name: "in-memory owner hold",
			build: func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				owner := uuid.NewString()
				id, incarnation := insertHeldReleaseReceipt(t, c, heldReleaseReceipt{kind: "quarantine", mode: memoryVectors, memoryOwner: owner, step: stepDone, finalized: true})
				return id, incarnation, domain.DeleteOperations{
					InMemory: true, MemoryOwner: owner, LegacyNamespace: calls.stub("namespace"), LegacyVectors: calls.stub("vectors"),
				}
			},
			want: []string{"namespace", "vectors"},
		},
	}
}

// guardedHeldRelease runs the release the way the maintenance entry points do.
func guardedHeldRelease(ctx context.Context, c *Client, id domain.DocumentID, incarnation string, ops domain.DeleteOperations) error {
	return guardedHeldReleaseThen(ctx, c, id, incarnation, ops, nil)
}

// guardedHeldReleaseThen also runs after, while the writer guard is still held,
// once the release has returned without error.
func guardedHeldReleaseThen(ctx context.Context, c *Client, id domain.DocumentID, incarnation string, ops domain.DeleteOperations, after func(context.Context) error) error {
	return c.RunWriterOperation(ctx, domain.WriterOperationHeldRelease, string(id)+":"+incarnation, func(ctx context.Context) error {
		if err := c.ReleaseHeldDeletion(ctx, id, incarnation, ops); err != nil {
			return err
		}
		if after == nil {
			return nil
		}
		return after(ctx)
	})
}

func startGuardedHeldRelease(ctx context.Context, c *Client, pause *heldReleasePause, id domain.DocumentID, incarnation string, ops domain.DeleteOperations) <-chan error {
	return startGuardedHeldReleaseThen(ctx, c, pause, id, incarnation, ops, nil)
}

func startGuardedHeldReleaseThen(ctx context.Context, c *Client, pause *heldReleasePause, id domain.DocumentID, incarnation string, ops domain.DeleteOperations, after func(context.Context) error) <-chan error {
	done := make(chan error, 1)
	traced := context.WithValue(ctx, heldReleasePauseKey{}, pause)
	go func() { done <- guardedHeldReleaseThen(traced, c, id, incarnation, ops, after) }()
	return done
}

func waitForHeldReleasePause(ctx context.Context, t *testing.T, pause *heldReleasePause, released <-chan error) uint32 {
	t.Helper()
	select {
	case pid := <-pause.paused:
		return pid
	case err := <-released:
		t.Fatalf("release ended before it reached the pause: %v", err)
	case <-ctx.Done():
		t.Fatal("release did not reach the pause before the watchdog")
	}
	return 0
}

// waitForFreezeBlockedBy returns the backend of a writer freeze that waits for
// the row lock held by the guard.
func waitForFreezeBlockedBy(ctx context.Context, t *testing.T, observer *pgx.Conn, guardPID uint32) uint32 {
	t.Helper()
	var freezePID uint32
	require.Eventually(t, func() bool {
		err := observer.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			WHERE datname=current_database() AND application_name=current_setting('application_name')
			AND wait_event_type='Lock'
			AND query LIKE '%vector_state s WHERE singleton FOR UPDATE%'
			AND $1::integer = ANY(pg_blocking_pids(pid)) LIMIT 1`, guardPID).Scan(&freezePID)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	return freezePID
}

// observeReleaseCommittedBeforeFreeze reports an error unless the release has
// already committed while the freeze still waits for the guard that is held.
// It runs inside the writer operation, so the release goroutine alone uses the
// observer connection and it returns errors instead of failing the test.
func observeReleaseCommittedBeforeFreeze(ctx context.Context, observer *pgx.Conn, guardPID, freezePID uint32, id domain.DocumentID) error {
	var freezeWaits bool
	if err := observer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
		WHERE pid=$1 AND wait_event_type='Lock' AND $2::integer = ANY(pg_blocking_pids(pid)))`, freezePID, guardPID).Scan(&freezeWaits); err != nil {
		return err
	}
	if !freezeWaits {
		return errors.New("the freeze no longer waits for the writer guard once the release returned")
	}
	var released bool
	if err := observer.QueryRow(ctx, `SELECT finalized AND NOT held AND step=$2 FROM document_deletions WHERE document_id=$1`,
		string(id), stepDone).Scan(&released); err != nil {
		return err
	}
	if !released {
		return errors.New("the receipt is not released while the freeze still waits")
	}
	return nil
}

func requireHoldsAdmissionLock(ctx context.Context, t *testing.T, observer *pgx.Conn, pid uint32) {
	t.Helper()
	key := ingestAdmissionLock
	var granted bool
	require.NoError(t, observer.QueryRow(ctx, `SELECT granted FROM pg_locks
		WHERE locktype='advisory' AND pid=$1 AND classid::bigint=$2 AND objid::bigint=$3 AND objsubid=1`,
		pid, key>>32, key&0xffffffff).Scan(&granted))
	require.True(t, granted)
}

func requireAdmissionWaiters(ctx context.Context, t *testing.T, observer *pgx.Conn, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		err := observer.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND application_name=current_setting('application_name')
			AND wait_event='advisory' AND query='SELECT pg_advisory_xact_lock($1)'`).Scan(&waiting)
		return err == nil && waiting == want
	}, 10*time.Second, 10*time.Millisecond)
}

func requirePoolIdle(t *testing.T, c *Client, observer *pgx.Conn) {
	t.Helper()
	require.Eventually(t, func() bool { return c.Pool.Stat().AcquiredConns() == 0 }, 5*time.Second, 10*time.Millisecond)
	requireDedicatedSessions(t, c, observer, 0)
	require.Zero(t, len(c.writerSlots), "no writer slot is left held")
}

func requireReleasedReceipt(t *testing.T, c *Client, id domain.DocumentID) {
	t.Helper()
	r := readReceipt(t, c, id)
	require.True(t, r.finalized)
	require.False(t, r.held)
	require.Equal(t, stepDone, r.step)
	require.Nil(t, r.source)
	require.Nil(t, r.claim)
}

func TestGuardedHeldReleaseSerializesWithFreeze(t *testing.T) {
	for _, poolSize := range []int{1, 4} {
		for _, route := range heldReleaseRoutes() {
			for _, stage := range []struct {
				name  string
				begin int
			}{{"claim", heldReleaseClaimBegin}, {"finalize", heldReleaseFinalBegin}} {
				t.Run(fmt.Sprintf("pool=%d/%s/%s", poolSize, route.name, stage.name), func(t *testing.T) {
					runGuardedReleaseDuringFreeze(t, poolSize, route, stage.begin)
				})
			}
		}
	}
}

func runGuardedReleaseDuringFreeze(t *testing.T, poolSize int, route heldReleaseRoute, beginStage int) {
	c, observer := sessionTestClientWithPool(t, poolSize, WithQueryTracer(heldReleasePauseTracer{}))
	watchdog, cancel := context.WithTimeout(t.Context(), heldReleaseWatchdog)
	defer cancel()
	calls := &heldReleaseCalls{}
	id, incarnation, ops := route.build(t, c, calls)
	pause := newHeldReleasePause(watchdog, beginStage)
	defer pause.resumeRelease()

	var guardBackend, freezeBackend atomic.Uint32
	released := startGuardedHeldReleaseThen(watchdog, c, pause, id, incarnation, ops, func(ctx context.Context) error {
		return observeReleaseCommittedBeforeFreeze(ctx, observer, guardBackend.Load(), freezeBackend.Load(), id)
	})
	mutationPID := waitForHeldReleasePause(watchdog, t, pause, released)
	guardPID := pause.guardPID(t)
	guardBackend.Store(guardPID)
	require.NotEqual(t, guardPID, mutationPID, "receipt updates run outside the writer guard")

	frozen := make(chan error, 1)
	go func() { frozen <- c.FreezeWriters(watchdog, "next") }()
	freezePID := waitForFreezeBlockedBy(watchdog, t, observer, guardPID)
	freezeBackend.Store(freezePID)
	requireHoldsAdmissionLock(watchdog, t, observer, freezePID)
	require.NotEqual(t, freezePID, mutationPID)
	require.Eventually(t, func() bool { return c.Pool.Stat().AcquiredConns() == 1 }, 5*time.Second, 10*time.Millisecond)

	type admission struct {
		outcome domain.AcceptOutcome
		err     error
	}
	var admissions chan admission
	if poolSize > 1 {
		// Admissions queued behind the freeze fill every pooled connection. With
		// their limit it takes other work to do that.
		c.admissions = nil
		admissions = make(chan admission, poolSize-1)
		for i := range poolSize - 1 {
			req := jobsRequest(fmt.Sprintf("admission queued behind the freeze %d", i))
			if i == 0 {
				req.Document.ID, req.CallerSupplied = id, true
			}
			go func() {
				result, err := c.AcceptDocument(watchdog, req)
				admissions <- admission{outcome: result.Outcome, err: err}
			}()
		}
		requireAdmissionWaiters(watchdog, t, observer, poolSize-1)
		require.Eventually(t, func() bool { return int(c.Pool.Stat().AcquiredConns()) == poolSize }, 5*time.Second, 10*time.Millisecond)
	}
	select {
	case freezeErr := <-frozen:
		t.Fatalf("freeze ended while the release was admitted: %v", freezeErr)
	default:
	}

	pause.resumeRelease()
	select {
	case releaseErr := <-released:
		// The release returned inside its writer guard: its receipt was
		// already released while the freeze still waited for that guard.
		require.NoError(t, releaseErr)
	case <-watchdog.Done():
		t.Fatal("release did not finish while a freeze waited for its guard")
	}
	select {
	case freezeErr := <-frozen:
		require.NoError(t, freezeErr)
	case <-watchdog.Done():
		t.Fatal("freeze did not finish after the release")
	}
	for range cap(admissions) {
		select {
		case got := <-admissions:
			require.NoError(t, got.err)
			require.Equal(t, domain.AcceptFrozen, got.outcome)
		case <-watchdog.Done():
			t.Fatal("queued admission did not finish after the freeze")
		}
	}

	requireReleasedReceipt(t, c, id)
	require.Equal(t, route.want, calls.list())
	pause.requireNoAdmissionLock(t)
	mutations := pause.statementsOutside(guardPID)
	require.NotEmpty(t, mutations)
	for _, statement := range mutations {
		require.NotEqual(t, freezePID, statement.pid)
	}
	requirePoolIdle(t, c, observer)
	require.NoError(t, c.ThawWriters(t.Context()))
	require.Equal(t, domain.AcceptAccepted, admit(t.Context(), t, c, id, "admitted after the release and thaw"))
}

func TestGuardedHeldReleaseRefusedWhileFrozen(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 1, WithQueryTracer(heldReleasePauseTracer{}))
	watchdog, cancel := context.WithTimeout(t.Context(), heldReleaseWatchdog)
	defer cancel()
	calls := &heldReleaseCalls{}
	id, incarnation, _ := pendingHeldSource(t, c)
	ops := heldReleaseCountingOps(calls)
	before := snapshotHeldClaim(t.Context(), t, c, id)
	require.NoError(t, c.FreezeWriters(watchdog, "next"))

	pause := newHeldReleasePause(watchdog, heldReleaseNeverPause)
	released := startGuardedHeldRelease(watchdog, c, pause, id, incarnation, ops)
	select {
	case err := <-released:
		require.ErrorIs(t, err, domain.ErrWritersFrozen)
	case <-watchdog.Done():
		t.Fatal("the frozen gate did not refuse the release")
	}
	require.Empty(t, calls.list())
	require.Empty(t, pause.statementsOutside(pause.guardPID(t)), "no mutation session was opened")
	require.Equal(t, before, snapshotHeldClaim(t.Context(), t, c, id))
	require.NotNil(t, readReceipt(t, c, id).source)
	requirePoolIdle(t, c, observer)
	require.NoError(t, c.ThawWriters(t.Context()))
}

func TestGuardedHeldReleaseCancellationUnblocksFreeze(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 1, WithQueryTracer(heldReleasePauseTracer{}))
	watchdog, cancelWatchdog := context.WithTimeout(t.Context(), heldReleaseWatchdog)
	defer cancelWatchdog()
	calls := &heldReleaseCalls{}
	id, incarnation, key := pendingHeldSource(t, c)
	ops := heldReleaseCountingOps(calls)
	pause := newHeldReleasePause(watchdog, heldReleaseFinalBegin)
	defer pause.resumeRelease()
	releaseCtx, cancelRelease := context.WithCancel(watchdog)
	defer cancelRelease()

	released := startGuardedHeldRelease(releaseCtx, c, pause, id, incarnation, ops)
	waitForHeldReleasePause(watchdog, t, pause, released)
	frozen := make(chan error, 1)
	go func() { frozen <- c.FreezeWriters(watchdog, "next") }()
	waitForFreezeBlockedBy(watchdog, t, observer, pause.guardPID(t))

	cancelRelease()
	pause.resumeRelease()
	select {
	case releaseErr := <-released:
		require.ErrorIs(t, releaseErr, context.Canceled)
	case <-watchdog.Done():
		t.Fatal("canceled release did not return")
	}
	select {
	case freezeErr := <-frozen:
		require.NoError(t, freezeErr)
	case <-watchdog.Done():
		t.Fatal("freeze stayed blocked after the release was canceled")
	}

	r := readReceipt(t, c, id)
	require.True(t, r.held)
	require.False(t, r.finalized)
	require.Equal(t, stepDone, r.step)
	require.Equal(t, key, deref(r.source), "the source key stays recorded until the receipt is released")
	require.Nil(t, r.claim)
	require.Equal(t, []string{"source"}, calls.list())
	requirePoolIdle(t, c, observer)

	require.NoError(t, c.ThawWriters(t.Context()))
	require.NoError(t, guardedHeldRelease(t.Context(), c, id, incarnation, ops))
	require.Equal(t, []string{"source"}, calls.list(), "the retry does not delete the source again")
	requireReleasedReceipt(t, c, id)
}

type heldReleaseCheck struct {
	name string
	// seed returns the receipt the check starts from.
	seed func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations)
	// call changes the arguments before the release runs.
	call func(id *domain.DocumentID, incarnation *string)
	want error
}

func heldReleaseChecks() []heldReleaseCheck {
	reservation := func(mutate func(*heldReleaseReceipt, *domain.DeleteOperations)) func(*testing.T, *Client, *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
		return func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
			receipt := heldReleaseReceipt{kind: "legacy_reservation", mode: legacyVectors, index: "retired-index", source: "source/" + uuid.NewString(), step: stepSource}
			ops := heldReleaseCountingOps(calls)
			if mutate != nil {
				mutate(&receipt, &ops)
			}
			id, incarnation := insertHeldReleaseReceipt(t, c, receipt)
			return id, incarnation, ops
		}
	}
	return []heldReleaseCheck{
		{name: "invalid UUID", seed: reservation(nil), call: func(id *domain.DocumentID, _ *string) { *id = "not-a-uuid" }, want: domain.ErrDocumentNotFound},
		{name: "empty incarnation", seed: reservation(nil), call: func(_ *domain.DocumentID, incarnation *string) { *incarnation = "" }, want: domain.ErrDeletionPreconditionRequired},
		{name: "wrong incarnation", seed: reservation(nil), call: func(_ *domain.DocumentID, incarnation *string) { *incarnation = uuid.NewString() }, want: domain.ErrDeletionPreconditionFailed},
		{
			name: "released receipt",
			seed: reservation(func(r *heldReleaseReceipt, _ *domain.DeleteOperations) {
				r.kind, r.source, r.step, r.finalized, r.released = "quarantine", "", stepDone, true, true
			}),
			want: domain.ErrDeletionPreconditionFailed,
		},
		{
			name: "wrong vector index",
			seed: reservation(func(_ *heldReleaseReceipt, ops *domain.DeleteOperations) { ops.VectorIndex = "other-index" }),
			want: domain.ErrDeletionTargetMismatch,
		},
		{
			name: "revision receipt without a revision deleter",
			seed: reservation(func(r *heldReleaseReceipt, ops *domain.DeleteOperations) {
				r.kind, r.mode, r.source, r.step, r.finalized = "quarantine", revisionVectors, "", stepDone, true
				ops.RevisionVectors = nil
			}),
			want: domain.ErrVectorStorageUnavailable,
		},
		{
			name: "pending source without a source deleter",
			seed: reservation(func(_ *heldReleaseReceipt, ops *domain.DeleteOperations) { ops.Source = nil }),
			want: domain.ErrFileStorageUnavailable,
		},
		{
			name: "wrong source bucket",
			seed: reservation(func(_ *heldReleaseReceipt, ops *domain.DeleteOperations) { ops.SourceBucket = "elsewhere" }),
			want: domain.ErrDeletionTargetMismatch,
		},
		{
			name: "memory owner mismatch",
			seed: reservation(func(r *heldReleaseReceipt, ops *domain.DeleteOperations) {
				r.mode, r.index, r.memoryOwner = memoryVectors, "", uuid.NewString()
				ops.ConfirmedOfflineOwnerTerminated, ops.MemoryOwner, ops.VectorIndex = true, uuid.NewString(), ""
			}),
			want: domain.ErrDeletionTargetMismatch,
		},
		{
			name: "memory receipt without a confirmation",
			seed: reservation(func(r *heldReleaseReceipt, ops *domain.DeleteOperations) {
				r.mode, r.index, r.memoryOwner = memoryVectors, "", uuid.NewString()
				ops.VectorIndex = ""
			}),
			want: domain.ErrDeletionTargetMismatch,
		},
	}
}

func TestGuardedHeldReleaseKeepsReceiptChecks(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 2)
	entries := []struct {
		name string
		run  func(ctx context.Context, id domain.DocumentID, incarnation string, ops domain.DeleteOperations) error
	}{
		{"pooled", c.ReleaseHeldDeletion},
		{"guarded", func(ctx context.Context, id domain.DocumentID, incarnation string, ops domain.DeleteOperations) error {
			return guardedHeldRelease(ctx, c, id, incarnation, ops)
		}},
	}
	check := func(t *testing.T, tc heldReleaseCheck) {
		for _, entry := range entries {
			t.Run(entry.name, func(t *testing.T) {
				calls := &heldReleaseCalls{}
				id, incarnation, ops := tc.seed(t, c, calls)
				before := snapshotHeldClaim(t.Context(), t, c, id)
				callID, callIncarnation := id, incarnation
				if tc.call != nil {
					tc.call(&callID, &callIncarnation)
				}
				require.ErrorIs(t, entry.run(t.Context(), callID, callIncarnation, ops), tc.want)
				require.Empty(t, calls.list())
				require.Equal(t, before, snapshotHeldClaim(t.Context(), t, c, id))
			})
		}
	}
	for _, tc := range heldReleaseChecks() {
		t.Run(tc.name, func(t *testing.T) { check(t, tc) })
	}
	t.Run("live document", func(t *testing.T) {
		check(t, heldReleaseCheck{
			seed: func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				doc := acceptDocument(t, c, "live row with a receipt", false, false)
				_, err := c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,vector_index,step,held,finalized)
					VALUES($1,$2,'legacy_reservation','legacy','retired-index',0,TRUE,FALSE)`, string(doc.id), doc.incarnation)
				require.NoError(t, err)
				return doc.id, doc.incarnation, heldReleaseCountingOps(calls)
			},
			want: domain.ErrDeletionPreconditionFailed,
		})
	})
	t.Run("live claim", func(t *testing.T) {
		check(t, heldReleaseCheck{
			seed: func(t *testing.T, c *Client, calls *heldReleaseCalls) (domain.DocumentID, string, domain.DeleteOperations) {
				id, incarnation, _ := pendingHeldSource(t, c)
				_, err := c.Pool.Exec(t.Context(), `UPDATE document_deletions SET claim=$2,claim_until=clock_timestamp()+interval '1 minute'
					WHERE document_id=$1`, string(id), uuid.NewString())
				require.NoError(t, err)
				return id, incarnation, heldReleaseCountingOps(calls)
			},
			want: domain.ErrDeletionBusy,
		})
	})
	requirePoolIdle(t, c, observer)
}

func TestGuardedHeldReleaseConcurrentContenders(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 4)
	watchdog, cancel := context.WithTimeout(t.Context(), heldReleaseWatchdog)
	defer cancel()
	id, incarnation, _ := pendingHeldSource(t, c)
	started, resume := make(chan struct{}), make(chan struct{})
	resumeSource := sync.OnceFunc(func() { close(resume) })
	defer resumeSource()
	calls := &heldReleaseCalls{}
	ops := heldReleaseCountingOps(calls)
	ops.Source = func(ctx context.Context, _ string) error {
		calls.add("source")
		close(started)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	released := make(chan error, 1)
	go func() { released <- guardedHeldRelease(watchdog, c, id, incarnation, ops) }()
	select {
	case <-started:
	case err := <-released:
		t.Fatalf("release ended before source cleanup: %v", err)
	case <-watchdog.Done():
		t.Fatal("release did not reach source cleanup")
	}

	duplicateCalls := &heldReleaseCalls{}
	require.ErrorIs(t, guardedHeldRelease(watchdog, c, id, incarnation, heldReleaseCountingOps(duplicateCalls)), domain.ErrDeletionBusy)
	require.Empty(t, duplicateCalls.list())
	claimed := snapshotHeldClaim(t.Context(), t, c, id)
	require.NotNil(t, claimed.claim)
	quarantined, err := c.QuarantineDeletion(watchdog, id, domain.QuarantineTarget{VectorMode: legacyVectors, VectorIndex: "retired-index"})
	require.NoError(t, err)
	require.Equal(t, incarnation, quarantined.Incarnation)
	require.Equal(t, "legacy_reservation", quarantined.Kind)
	require.True(t, quarantined.Held)
	require.Equal(t, domain.AcceptDeletionConflict, admit(watchdog, t, c, id, "replacement during the release"))
	require.Equal(t, claimed, snapshotHeldClaim(t.Context(), t, c, id))

	resumeSource()
	select {
	case releaseErr := <-released:
		require.NoError(t, releaseErr)
	case <-watchdog.Done():
		t.Fatal("release did not finish")
	}
	require.Equal(t, []string{"source"}, calls.list())
	requireReleasedReceipt(t, c, id)
	require.Equal(t, domain.AcceptAccepted, admit(t.Context(), t, c, id, "replacement after the release"))
	requirePoolIdle(t, c, observer)
}

func TestGuardedHeldReleaseChecksLostFinalReply(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dropGuard bool
	}{
		{name: "guard reads the outcome"},
		{name: "guard connection lost before the read", dropGuard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, observer := sessionTestClientWithPool(t, 1)
			watchdog, cancel := context.WithTimeout(t.Context(), heldReleaseWatchdog)
			defer cancel()
			id := domain.DocumentID(uuid.NewString())
			hold, err := c.QuarantineDeletion(watchdog, id, domain.QuarantineTarget{VectorMode: legacyVectors, VectorIndex: "retired-index"})
			require.NoError(t, err)
			guard, closeGuard, returnSlot, err := c.openWriterSession(watchdog, c.gateWriter)
			require.NoError(t, err)
			defer returnSlot()
			defer closeGuard()
			config := c.Pool.Config().ConnConfig
			conn, err := pgx.ConnectConfig(watchdog, config)
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close(context.Background())) }()

			// The freeze takes the only pooled connection and waits for the guard.
			frozen := make(chan error, 1)
			go func() { frozen <- c.FreezeWriters(watchdog, "next") }()
			waitForFreezeBlockedBy(watchdog, t, observer, guard.Conn().PgConn().PID())
			require.EqualValues(t, 1, c.Pool.Stat().AcquiredConns())

			claim := uuid.NewString()
			ops := domain.DeleteOperations{VectorIndex: hold.VectorIndex}
			h := heldRelease{db: conn, outcome: guard, claimConnConfig: config}
			_, uncertain, err := h.claimHeldDeletion(watchdog, id, hold.Incarnation, claim, time.Minute, ops)
			require.NoError(t, err)
			require.False(t, uncertain)
			lostReply := errors.New("final release reply lost")
			h = interceptFirstHeldReleaseCommit(h, func(ctx context.Context, tx pgx.Tx) error {
				require.NoError(t, tx.Commit(ctx))
				if tc.dropGuard {
					require.NoError(t, guard.Conn().Close(ctx))
				}
				return lostReply
			})
			finalizeErr := h.finalizeRelease(watchdog, id, hold.Incarnation, claim)
			if tc.dropGuard {
				require.ErrorIs(t, finalizeErr, lostReply)
			} else {
				require.NoError(t, finalizeErr)
			}
			if !tc.dropGuard {
				require.EqualValues(t, 1, c.Pool.Stat().AcquiredConns(), "the read never asked the pool for a connection")
			}
			var finalized, held bool
			require.NoError(t, observer.QueryRow(watchdog, `SELECT finalized,held FROM document_deletions WHERE document_id=$1`, string(id)).Scan(&finalized, &held))
			require.True(t, finalized)
			require.False(t, held)

			closeGuard()
			select {
			case freezeErr := <-frozen:
				require.NoError(t, freezeErr)
			case <-watchdog.Done():
				t.Fatal("freeze did not finish after the guard closed")
			}
			require.NoError(t, c.ThawWriters(t.Context()))
		})
	}
}

func TestHeldReleaseGuardScope(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 2)
	other := otherConnection(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), heldReleaseWatchdog)
	defer cancel()
	target := uuid.NewString() + ":" + uuid.NewString()

	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationDelete, target, func(ctx context.Context) error {
		require.Nil(t, c.sessionHeldReleaseGuard(ctx))
		return nil
	}))
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationHeldRelease, target, func(ctx context.Context) error {
		require.NotNil(t, c.sessionHeldReleaseGuard(ctx))
		require.Nil(t, other.sessionHeldReleaseGuard(ctx), "the guard belongs to the client that opened it")
		return nil
	}))
	require.Nil(t, c.sessionHeldReleaseGuard(ctx))
	// The other client shares the application name the session count filters
	// on, so its pooled connections would be counted as dedicated sessions.
	require.NoError(t, other.Close(ctx))

	_, err := c.Pool.Exec(ctx, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	require.NoError(t, err)
	require.NoError(t, c.RunWriterOperation(ctx, domain.WriterOperationHeldRelease, target, func(ctx context.Context) error {
		require.Nil(t, c.sessionHeldReleaseGuard(ctx), "a journaled release holds no guard")
		requireDedicatedSessionsContext(ctx, t, c, observer, 0)
		return nil
	}))
}

func TestJournaledHeldReleaseRefusesFreezePromptly(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 2, WithQueryTracer(heldReleasePauseTracer{}))
	watchdog, cancel := context.WithTimeout(t.Context(), heldReleaseWatchdog)
	defer cancel()
	_, err := c.Pool.Exec(watchdog, `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	require.NoError(t, err)
	id, incarnation, _ := pendingHeldSource(t, c)
	started, resume := make(chan struct{}), make(chan struct{})
	resumeSource := sync.OnceFunc(func() { close(resume) })
	defer resumeSource()
	calls := &heldReleaseCalls{}
	ops := heldReleaseCountingOps(calls)
	ops.Source = func(ctx context.Context, _ string) error {
		calls.add("source")
		close(started)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pause := newHeldReleasePause(watchdog, heldReleaseNeverPause)
	released := startGuardedHeldRelease(watchdog, c, pause, id, incarnation, ops)
	select {
	case <-started:
	case err := <-released:
		t.Fatalf("release ended before source cleanup: %v", err)
	case <-watchdog.Done():
		t.Fatal("release did not reach source cleanup")
	}

	var pending *ErrWriterOperationsPending
	require.ErrorAs(t, c.FreezeWriters(watchdog, "next"), &pending)
	require.EqualValues(t, 1, pending.Count)
	require.Eventually(t, func() bool { return c.Pool.Stat().AcquiredConns() == 0 }, 5*time.Second, 10*time.Millisecond)

	resumeSource()
	select {
	case releaseErr := <-released:
		require.NoError(t, releaseErr)
	case <-watchdog.Done():
		t.Fatal("journaled release did not finish")
	}
	pause.requireNoAdmissionLock(t)
	var journaled int
	require.NoError(t, c.Pool.QueryRow(watchdog, `SELECT count(*) FROM vector_writer_operations`).Scan(&journaled))
	require.Zero(t, journaled)
	requireReleasedReceipt(t, c, id)
	require.NoError(t, c.FreezeWriters(watchdog, "next"))
	require.NoError(t, c.ThawWriters(t.Context()))
	requirePoolIdle(t, c, observer)
}

func TestGuardedHeldReleaseConnectFailure(t *testing.T) {
	c, observer := sessionTestClientWithPool(t, 2)
	id, incarnation, _ := pendingHeldSource(t, c)
	calls := &heldReleaseCalls{}
	before := snapshotHeldClaim(t.Context(), t, c, id)
	guard, closeGuard, returnSlot, err := c.openWriterSession(t.Context(), c.gateWriter)
	require.NoError(t, err)
	defer returnSlot()
	defer closeGuard()

	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err = c.releaseHeldWithSession(expired, guard, false, id, incarnation, heldReleaseCountingOps(calls))
	require.ErrorContains(t, err, "connect held release")
	require.Empty(t, calls.list())
	require.Equal(t, before, snapshotHeldClaim(t.Context(), t, c, id))
	requireDedicatedSessions(t, c, observer, 1)
	closeGuard()
	requireDedicatedSessions(t, c, observer, 0)
}
