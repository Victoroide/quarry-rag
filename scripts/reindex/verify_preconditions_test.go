package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

const setPendingWriteSQL = `UPDATE vector_generations SET pending_write=TRUE, pending_write_id=gen_random_uuid() WHERE name='g2'`

// approvedQueryOnlyGeneration stages g2 from a live generation whose profile is unattested, freezes writers and
// records a passing verification that relies on the live serving query encoder settings and query fixtures.
func approvedQueryOnlyGeneration(t *testing.T) (*harness, *fixture, options) {
	t.Helper()
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	profile := h.profileFile("target.json", testProfile(sourceModel))
	report, err := h.run(options{Generation: "g2", Profile: profile, TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true, MaxEmbedCalls: 1000})
	require.NoError(t, err)
	require.Equal(t, true, report["complete"])
	_, err = h.run(freezeOptions("g2", true))
	require.NoError(t, err)

	profileHash := testProfile(sourceModel).Hash()
	data, err := json.Marshal(fullQueryFixtures(f, profileHash))
	require.NoError(t, err)
	apply := verifyOptions("g2")
	apply.Apply = true
	apply.QueryFixtures = filepath.Join(h.dir, "queries.json")
	require.NoError(t, os.WriteFile(apply.QueryFixtures, data, 0o600))
	report, err = h.run(apply)
	require.NoError(t, err)
	require.Equal(t, true, report["recorded"])
	require.Equal(t, true, report["sample"].(map[string]any)["source_profile_query_only"])
	requireGenerationState(t, f, pgstore.StateVerified)
	return h, f, apply
}

// approvalEvidence captures the fields an approval consists of.
func approvalEvidence(t *testing.T, f *fixture) *pgstore.Generation {
	t.Helper()
	row := requireGenerationState(t, f, pgstore.StateVerified)
	require.NotEmpty(t, row.CorpusDigest)
	require.NotNil(t, row.VerifiedAt)
	require.NotEqual(t, "null", string(row.Verification))
	return row
}

// requireStillApproved asserts the row still holds exactly the approval it held before the invocation.
func requireStillApproved(t *testing.T, f *fixture, before *pgstore.Generation) {
	t.Helper()
	after := approvalEvidence(t, f)
	require.Equal(t, before.CorpusDigest, after.CorpusDigest)
	require.True(t, before.VerifiedAt.Equal(*after.VerifiedAt))
	require.JSONEq(t, string(before.Verification), string(after.Verification))
	require.Equal(t, before.EverActive, after.EverActive)
}

// requireBareApplyError asserts an applied verification failed before it revoked anything and said so.
func requireBareApplyError(t *testing.T, err error, out string) {
	t.Helper()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "revoked")
	require.NotContains(t, err.Error(), "did not finish")
	require.Empty(t, out)
}

func TestVerifyApplyPreconditionsKeepApproval(t *testing.T) {
	t.Run("profile-drift", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
		apply.Profile = h.profileFile("drift.json", testProfile("model-b"))
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
		requireStillApproved(t, f, before)
	})

	t.Run("pending-write", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
		_, err := f.pg.Pool.Exec(t.Context(), setPendingWriteSQL)
		require.NoError(t, err)
		var out bytes.Buffer

		err = h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.ErrorContains(t, err, "has an unconfirmed target write")
		requireStillApproved(t, f, before)
	})

	t.Run("not-registered", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
		apply.Generation = "g9"
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.ErrorContains(t, err, "is not registered")
		requireStillApproved(t, f, before)
	})

	t.Run("missing-encoder", func(t *testing.T) {
		h, f, apply := approvedQueryOnlyGeneration(t)
		before := approvalEvidence(t, f)
		h.deps.cfg.EmbeddingModelRevision = ""
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.ErrorContains(t, err, "configure the live serving query encoder for verification")
		requireStillApproved(t, f, before)
	})

	t.Run("open-target", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == "g2" {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.EqualError(t, err, "open the target: "+errInjected.Error())
		require.ErrorIs(t, err, errInjected)
		requireStillApproved(t, f, before)
	})

	t.Run("open-target-retired", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		_, err := f.pg.Pool.Exec(t.Context(), `UPDATE vector_generations SET ever_active=TRUE WHERE name='g2'`)
		require.NoError(t, err)
		before := approvalEvidence(t, f)
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == "g2" {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer

		err = h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.EqualError(t, err, "open the target: "+errInjected.Error())
		requireStillApproved(t, f, before)
	})

	t.Run("open-baseline", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
		closed := 0
		base := h.deps.open
		h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
			if spec.Generation == domain.LegacyGeneration {
				return nil, nil, "", errInjected
			}
			target, closeTarget, host, err := base(ctx, spec)
			if err != nil {
				return nil, nil, "", err
			}
			return target, func() { closed++; closeTarget() }, host, nil
		}
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireBareApplyError(t, err, out.String())
		require.ErrorContains(t, err, "open the current target as the baseline")
		require.ErrorIs(t, err, errInjected)
		require.Equal(t, 1, closed, "the opened target must be closed when the baseline cannot be opened")
		requireStillApproved(t, f, before)
	})

	t.Run("canceled-before-begin", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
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
		requireBareApplyError(t, err, out.String())
		require.ErrorIs(t, err, context.Canceled)
		requireStillApproved(t, f, before)
	})
}

func TestVerifyApplyGuardAfterRevocation(t *testing.T) {
	t.Run("pending-write-after-open", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		base := h.deps.open
		h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
			target, closeTarget, host, err := base(ctx, spec)
			if err == nil && spec.Generation == "g2" {
				_, err = f.pg.Pool.Exec(ctx, setPendingWriteSQL)
			}
			return target, closeTarget, host, err
		}
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorContains(t, err, "has an unconfirmed target write")
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("profile-drift-after-open", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		apply.Profile = h.profileFile("g2.json", testProfile(sourceModel))
		base := h.deps.open
		h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
			target, closeTarget, host, err := base(ctx, spec)
			if err == nil && spec.Generation == "g2" {
				err = os.WriteFile(apply.Profile, mustJSON(t, testProfile("model-b")), 0o600)
			}
			return target, closeTarget, host, err
		}
		var out bytes.Buffer

		err := h.runTo(apply, &out)
		requireVerifyUnfinished(t, err, out.String())
		require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("canceled-after-begin", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlBeginVerification, sqlVectorStateRead, injectCancel(cancel))

		out, err := runTraced(ctx, tracedDeps(t, h, tr), apply)
		requireVerifyUnfinished(t, err, out)
		require.ErrorIs(t, err, context.Canceled)
		tr.requireInjected(t)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}

func TestSameVerifyInputs(t *testing.T) {
	verifiedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	base := func() verifyInputs {
		return verifyInputs{
			row: &pgstore.Generation{
				Name: "g2", Store: "pinecone", Target: "quarry-g2", Host: "quarry-g2-host", Profile: testProfile(sourceModel), Origin: "staged",
				State: pgstore.StateVerified, CorpusDigest: "digest", VerifiedAt: &verifiedAt, Verification: json.RawMessage(`{"passed":true}`),
			},
			sourceProfile: testProfile(sourceModel),
			sourceHost:    "quarry-host",
		}
	}
	require.True(t, sameVerifyInputs(base(), base()))

	for name, mutate := range map[string]func(*verifyInputs){
		"name":              func(in *verifyInputs) { in.row.Name = "g3" },
		"store":             func(in *verifyInputs) { in.row.Store = "postgres" },
		"target":            func(in *verifyInputs) { in.row.Target = "other" },
		"host":              func(in *verifyInputs) { in.row.Host = "other-host" },
		"profile":           func(in *verifyInputs) { in.row.Profile = testProfile("model-b") },
		"origin":            func(in *verifyInputs) { in.row.Origin = "attested" },
		"source profile":    func(in *verifyInputs) { in.sourceProfile = testProfile("model-b") },
		"source host":       func(in *verifyInputs) { in.sourceHost = "other-host" },
		"source query only": func(in *verifyInputs) { in.sourceQueryOnly = true },
	} {
		t.Run("differs/"+name, func(t *testing.T) {
			changed := base()
			mutate(&changed)
			require.False(t, sameVerifyInputs(base(), changed))
			require.False(t, sameVerifyInputs(changed, base()))
		})
	}

	for name, mutate := range map[string]func(*verifyInputs){
		"state":         func(in *verifyInputs) { in.row.State = pgstore.StateStaging },
		"corpus digest": func(in *verifyInputs) { in.row.CorpusDigest = "" },
		"verified at":   func(in *verifyInputs) { in.row.VerifiedAt = nil },
		"verification":  func(in *verifyInputs) { in.row.Verification = nil },
	} {
		t.Run("ignores/"+name, func(t *testing.T) {
			changed := base()
			mutate(&changed)
			require.True(t, sameVerifyInputs(base(), changed))
		})
	}
}
