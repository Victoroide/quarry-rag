package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// Substrings of the statements the reindex steps run, used to place a fault between two of them.
const (
	sqlFreezeWriters       = "SET frozen=TRUE"
	sqlThawWriters         = "SET frozen=FALSE"
	sqlBeginVerification   = "WHERE name=$1 AND state <> 'active'"
	sqlRecordVerification  = "SET state='verified'"
	sqlWriterQuiesce       = "SELECT frozen, COALESCE(frozen_at + make_interval"
	sqlVectorStateRead     = "SELECT active_generation, frozen, frozen_at"
	sqlGenerationRowRead   = "SELECT name, store, target, host, profile"
	appliedStepTestTimeout = 30 * time.Second
)

// appliedStepTracer injects one fault at the first statement containing target that starts after a statement
// containing after. An empty after places the fault at the first matching statement. It does nothing until armed,
// so the statements a new client runs while connecting never trigger it.
type appliedStepTracer struct {
	mu        sync.Mutex
	armed     bool
	seen      bool
	injected  bool
	after     string
	target    string
	inject    func(context.Context, *pgx.Conn) error
	injectErr error
	queryErr  error
}

func newAppliedStepTracer(after, target string, inject func(context.Context, *pgx.Conn) error) *appliedStepTracer {
	return &appliedStepTracer{after: after, target: target, inject: inject}
}

func (tr *appliedStepTracer) arm() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.armed = true
}

func (tr *appliedStepTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	fire := false
	switch {
	case !tr.armed:
	case tr.after != "" && !tr.seen:
		tr.seen = strings.Contains(data.SQL, tr.after)
	case !tr.injected && strings.Contains(data.SQL, tr.target):
		tr.injected, fire = true, true
	}
	tr.mu.Unlock()
	if fire {
		err := tr.inject(ctx, conn)
		tr.mu.Lock()
		tr.injectErr = err
		tr.mu.Unlock()
	}
	return ctx
}

// TraceQueryEnd records the first error a statement reports after the fault was injected.
func (tr *appliedStepTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.injected && tr.queryErr == nil {
		tr.queryErr = data.Err
	}
}

func (tr *appliedStepTracer) requireInjected(t *testing.T) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	require.True(t, tr.injected, "the fault was never injected: no statement containing %q followed %q", tr.target, tr.after)
	require.NoError(t, tr.injectErr)
}

func (tr *appliedStepTracer) cause() error {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.queryErr
}

func injectUndefinedTable(ctx context.Context, conn *pgx.Conn) error {
	_, err := conn.PgConn().Exec(ctx, `SET search_path TO pg_catalog`).ReadAll()
	return err
}

// injectHiddenRegistry renames the generation registry inside the transaction of
// a statement that names its schema, which a search path change cannot reach.
// The rename rolls back with the failed transaction.
func injectHiddenRegistry(ctx context.Context, conn *pgx.Conn) error {
	_, err := conn.PgConn().Exec(ctx, `ALTER TABLE vector_generations RENAME TO vector_generations_hidden`).ReadAll()
	return err
}

func injectCancel(cancel context.CancelFunc) func(context.Context, *pgx.Conn) error {
	return func(context.Context, *pgx.Conn) error {
		cancel()
		return nil
	}
}

// requireUndefinedTable asserts the injected PostgreSQL error is still reachable through the wrapped error.
func requireUndefinedTable(t *testing.T, err error, tr *appliedStepTracer) {
	t.Helper()
	tr.requireInjected(t)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42P01", pgErr.Code)
	require.NotNil(t, tr.cause())
	require.ErrorIs(t, err, tr.cause())
}

// requireClientErrorOnly asserts the command returned the error the PostgreSQL client produced for the injected
// fault, with no wording of its own: the client wraps the driver error once and the command adds nothing.
func requireClientErrorOnly(t *testing.T, err error, tr *appliedStepTracer) {
	t.Helper()
	require.Equal(t, tr.cause(), errors.Unwrap(err), "the command must return the client error unchanged")
	require.True(t, strings.HasSuffix(err.Error(), tr.cause().Error()))
}

// tracedDeps routes the statements of one invocation through the tracer and arms it.
func tracedDeps(t *testing.T, h *harness, tr *appliedStepTracer) deps {
	t.Helper()
	d := traceActivation(t, h.deps, tr)
	tr.arm()
	return d
}

// runTraced runs one invocation and returns its report text and error.
func runTraced(ctx context.Context, d deps, opts options) (string, error) {
	var out bytes.Buffer
	err := execute(ctx, d, opts, &out, time.Millisecond)
	return out.String(), err
}

func requireWritersFrozen(t *testing.T, f *fixture, frozen bool) {
	t.Helper()
	if frozen {
		require.ErrorIs(t, f.pg.WritersOpen(t.Context()), domain.ErrWritersFrozen)
		return
	}
	require.NoError(t, f.pg.WritersOpen(t.Context()))
}

func freezeOptions(generation string, apply bool) options {
	return options{Generation: generation, Freeze: true, Apply: apply, Quiesce: 0}
}

func TestFreezeQuiesceErrorNamesFreeze(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
	defer cancel()
	tr := newAppliedStepTracer(sqlFreezeWriters, sqlWriterQuiesce, injectUndefinedTable)

	out, err := runTraced(ctx, tracedDeps(t, h, tr), freezeOptions("g2", true))
	require.ErrorContains(t, err, `writers were frozen for generation "g2", but their state could not be read: `)
	require.NotContains(t, err.Error(), "have settled")
	requireUndefinedTable(t, err, tr)
	require.Equal(t, 1, strings.Count(err.Error(), "writers were frozen"))
	require.Empty(t, out)
	requireWritersFrozen(t, f, true)
}

func TestFreezeStateErrorNamesFreeze(t *testing.T) {
	t.Run("42P01", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlFreezeWriters, sqlVectorStateRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), freezeOptions("g2", true))
		require.ErrorContains(t, err, `writers were frozen for generation "g2" and have settled, but their state could not be read: `)
		requireUndefinedTable(t, err, tr)
		require.Equal(t, 1, strings.Count(err.Error(), "writers were frozen"))
		require.Empty(t, out)
		requireWritersFrozen(t, f, true)
	})

	t.Run("canceled", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlFreezeWriters, sqlVectorStateRead, injectCancel(cancel))

		out, err := runTraced(ctx, tracedDeps(t, h, tr), freezeOptions("g2", true))
		tr.requireInjected(t)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, `writers were frozen for generation "g2" and have settled, but their state could not be read: `)
		require.Empty(t, out)
		requireWritersFrozen(t, f, true)
	})

	t.Run("preview", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer("", sqlVectorStateRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), freezeOptions("g2", false))
		requireUndefinedTable(t, err, tr)
		require.NotContains(t, err.Error(), "frozen for generation")
		requireClientErrorOnly(t, err, tr)
		require.Empty(t, out)
		requireWritersFrozen(t, f, false)
	})
}

func TestFreezeMutationErrorStaysBare(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
	defer cancel()
	// The freeze statement is schema-qualified, so the fault is a canceled context rather than a missing table.
	tr := newAppliedStepTracer("", sqlFreezeWriters, injectCancel(cancel))

	out, err := runTraced(ctx, tracedDeps(t, h, tr), freezeOptions("g2", true))
	tr.requireInjected(t)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "freeze writers")
	require.NotContains(t, err.Error(), "writers were frozen")
	require.Empty(t, out)
	requireWritersFrozen(t, f, false)
}

func TestThawStateErrorNamesThaw(t *testing.T) {
	frozen := func(t *testing.T) (*fixture, *harness) {
		t.Helper()
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		_, err := h.run(freezeOptions("g2", true))
		require.NoError(t, err)
		requireWritersFrozen(t, f, true)
		return f, h
	}
	thaw := options{Thaw: true, Apply: true}

	t.Run("42P01", func(t *testing.T) {
		f, h := frozen(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlThawWriters, sqlVectorStateRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), thaw)
		require.ErrorContains(t, err, "writers were thawed, but their state could not be read: ")
		requireUndefinedTable(t, err, tr)
		require.Equal(t, 1, strings.Count(err.Error(), "writers were thawed"))
		require.Empty(t, out)
		requireWritersFrozen(t, f, false)
	})

	t.Run("canceled", func(t *testing.T) {
		f, h := frozen(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlThawWriters, sqlVectorStateRead, injectCancel(cancel))

		out, err := runTraced(ctx, tracedDeps(t, h, tr), thaw)
		tr.requireInjected(t)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "writers were thawed, but their state could not be read: ")
		require.Empty(t, out)
		requireWritersFrozen(t, f, false)
	})

	t.Run("not-frozen", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		// ThawWriters reads the state once and stops when nothing is frozen, so the fault lands on the next read.
		tr := newAppliedStepTracer(sqlVectorStateRead, sqlVectorStateRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), thaw)
		require.ErrorContains(t, err, "writers were thawed, but their state could not be read: ")
		requireUndefinedTable(t, err, tr)
		require.Empty(t, out)
		requireWritersFrozen(t, f, false)
	})

	t.Run("preview", func(t *testing.T) {
		f, h := frozen(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer("", sqlVectorStateRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), options{Thaw: true})
		requireUndefinedTable(t, err, tr)
		require.NotContains(t, err.Error(), "writers were thawed")
		requireClientErrorOnly(t, err, tr)
		require.Empty(t, out)
		requireWritersFrozen(t, f, true)
	})
}

// verifyApplyOptions completes the verification options, so a run through execute scans the whole fixture corpus.
func verifyApplyOptions(generation string) options {
	base := verifyOptions(generation)
	full := defaultOptions()
	full.Generation, full.Verify, full.Apply = base.Generation, true, true
	full.SampleSize, full.TopK, full.ScopeDocuments, full.MinRecall, full.MaxP95 = base.SampleSize, base.TopK, base.ScopeDocuments, base.MinRecall, base.MaxP95
	return full
}

// approvedGeneration stages g2, freezes writers for it and records a passing verification.
func approvedGeneration(t *testing.T) (*harness, *fixture, options) {
	t.Helper()
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
	_, err := h.run(freezeOptions("g2", true))
	require.NoError(t, err)
	apply := verifyApplyOptions("g2")
	_, err = h.run(apply)
	require.NoError(t, err)
	requireGenerationState(t, f, pgstore.StateVerified)
	return h, f, apply
}

func requireGenerationState(t *testing.T, f *fixture, state string) *pgstore.Generation {
	t.Helper()
	row, err := f.pg.Generation(t.Context(), "g2")
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, state, row.State)
	return row
}

// requireApprovalCleared asserts the approval and its evidence are gone from the row.
func requireApprovalCleared(t *testing.T, f *fixture, state string) {
	t.Helper()
	row := requireGenerationState(t, f, state)
	require.Empty(t, row.CorpusDigest)
	require.Nil(t, row.VerifiedAt)
	require.JSONEq(t, "null", string(row.Verification))
}

const verifyUnfinished = `generation "g2": any earlier approval was revoked, but verification did not finish: `

func requireVerifyUnfinished(t *testing.T, err error, out string) {
	t.Helper()
	require.ErrorContains(t, err, verifyUnfinished)
	require.Equal(t, 1, strings.Count(err.Error(), "revoked"))
	require.Empty(t, out)
}

func withOpenFault(h *harness, fault func(spec targetSpec) error) {
	base := h.deps.open
	h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
		if err := fault(spec); err != nil {
			return nil, nil, "", err
		}
		return base(ctx, spec)
	}
}

func TestVerifyAppliedStepErrors(t *testing.T) {
	t.Run("generation-read", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlBeginVerification, sqlGenerationRowRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), apply)
		requireVerifyUnfinished(t, err, out)
		requireUndefinedTable(t, err, tr)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("state-read", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlBeginVerification, sqlVectorStateRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), apply)
		requireVerifyUnfinished(t, err, out)
		requireUndefinedTable(t, err, tr)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("profile-drift", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		apply.Profile = h.profileFile("drift.json", testProfile("model-b"))
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("open-target", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == "g2" {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorContains(t, err, "open the target")
		require.ErrorIs(t, err, errInjected)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("open-target-retired", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		_, err := f.pg.Pool.Exec(t.Context(), `UPDATE vector_generations SET ever_active=TRUE WHERE name='g2'`)
		require.NoError(t, err)
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == "g2" {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer

		err = h.runTo(apply, &out)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorIs(t, err, errInjected)
		requireApprovalCleared(t, f, pgstore.StateRetired)
	})

	t.Run("open-baseline", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == domain.LegacyGeneration {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorContains(t, err, "open the current target as the baseline")
		require.ErrorIs(t, err, errInjected)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("scan-canceled", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		base := h.deps.open
		h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
			target, closeTarget, host, err := base(ctx, spec)
			if spec.Generation == domain.LegacyGeneration {
				cancel()
			}
			return target, closeTarget, host, err
		}
		var out bytes.Buffer

		err := execute(ctx, h.deps, apply, &out, time.Millisecond)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorIs(t, err, context.Canceled)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("record", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlBeginVerification, sqlRecordVerification, injectHiddenRegistry)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), apply)
		require.ErrorContains(t, err, `generation "g2" passed verification and any earlier approval was revoked, but the result could not be recorded: `)
		require.NotContains(t, err.Error(), "did not finish")
		require.Equal(t, 1, strings.Count(err.Error(), "revoked"))
		requireUndefinedTable(t, err, tr)
		require.Empty(t, out)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("not-verified", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		missingID := string(f.chunks[f.docs[0].ID][1].ID)
		require.NoError(t, h.stores.index("quarry-g2").DeleteVectorsByID(t.Context(), []string{missingID}))

		report, err := h.run(apply)
		require.EqualError(t, err, `generation "g2" failed verification and any earlier approval was revoked: the target did not pass verification`)
		require.ErrorIs(t, err, errNotVerified)
		require.Equal(t, 1, strings.Count(err.Error(), "revoked"))
		require.Equal(t, false, report["passed"], "the report is written before the error")
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})
}

func TestVerifyPreviewStepErrorsStayBare(t *testing.T) {
	requireBare := func(t *testing.T, err error, out string) {
		t.Helper()
		require.NotContains(t, err.Error(), "revoked")
		require.Empty(t, out)
	}
	requireStillApproved := func(t *testing.T, f *fixture) {
		t.Helper()
		row := requireGenerationState(t, f, pgstore.StateVerified)
		require.NotEmpty(t, row.CorpusDigest)
	}

	t.Run("generation-read", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		preview := apply
		preview.Apply = false
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer("", sqlGenerationRowRead, injectUndefinedTable)

		out, err := runTraced(ctx, tracedDeps(t, h, tr), preview)
		requireUndefinedTable(t, err, tr)
		requireBare(t, err, out)
		requireStillApproved(t, f)
	})

	t.Run("open-target", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		preview := apply
		preview.Apply = false
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == "g2" {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer

		err := h.runTo(preview, &out)
		require.ErrorIs(t, err, errInjected)
		require.EqualError(t, err, "open the target: "+errInjected.Error())
		requireBare(t, err, out.String())
		requireStillApproved(t, f)
	})

	t.Run("scan-canceled", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		preview := apply
		preview.Apply = false
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		base := h.deps.open
		h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
			target, closeTarget, host, err := base(ctx, spec)
			if spec.Generation == domain.LegacyGeneration {
				cancel()
			}
			return target, closeTarget, host, err
		}
		var out bytes.Buffer

		err := execute(ctx, h.deps, preview, &out, time.Millisecond)
		require.ErrorIs(t, err, context.Canceled)
		requireBare(t, err, out.String())
		requireStillApproved(t, f)
	})

	t.Run("not-verified", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		preview := apply
		preview.Apply = false
		missingID := string(f.chunks[f.docs[0].ID][1].ID)
		require.NoError(t, h.stores.index("quarry-g2").DeleteVectorsByID(t.Context(), []string{missingID}))

		report, err := h.run(preview)
		require.EqualError(t, err, errNotVerified.Error())
		require.Equal(t, false, report["passed"])
		requireStillApproved(t, f)
	})

	t.Run("begin", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
		apply := verifyApplyOptions("g2")
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		require.ErrorContains(t, err, "writers are not frozen for generation")
		requireBare(t, err, out.String())
		requireGenerationState(t, f, pgstore.StateStaging)
	})
}
