package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type failingAfterEmbedder struct {
	model     string
	failAfter int32
	calls     atomic.Int32
	err       error
}

func (e *failingAfterEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if e.calls.Add(1) > e.failAfter {
		return nil, e.err
	}
	return embedWith(e.model, text), nil
}

func requireReportWriteError(t *testing.T, err error, out *hostedReportWriter, failure *hostedReportWriteError) {
	t.Helper()
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	var typed *hostedReportWriteError
	require.ErrorAs(t, err, &typed)
	require.Same(t, failure, typed)
	require.Equal(t, 1, out.attempts)
}

func TestReportWriteErrorFormatting(t *testing.T) {
	failure := &hostedReportWriteError{cause: io.ErrClosedPipe}

	t.Run("stage outcome precedence", func(t *testing.T) {
		rep := stageReport{Inconsistent: []string{"d1"}, Unsupported: []string{"d2"}}
		require.ErrorIs(t, stageOutcome(rep, errInjected), errInjected)

		incErr := stageOutcome(rep, nil)
		require.EqualError(t, incErr, "1 documents declare a chunk count that differs from their stored chunks")

		unsupErr := stageOutcome(stageReport{Unsupported: []string{"d2", "d3"}}, nil)
		require.EqualError(t, unsupErr, "2 documents require a hosted vector target, have no determinable published vector attempt, or have names in their vectors, which Pinecone does not take")

		require.NoError(t, stageOutcome(stageReport{}, nil))
	})

	t.Run("stage report write error", func(t *testing.T) {
		complete := stageReportWriteError(stageReport{
			Generation: "g2",
			Staged:     3,
			Chunks:     12,
			Pruned:     1,
			Complete:   true,
		}, failure)
		require.EqualError(t, complete, `generation "g2" staged 3 documents and 12 chunks and pruned 1 documents, and staging is complete, but its report could not be written: `+failure.Error())
		require.ErrorIs(t, complete, io.ErrClosedPipe)
		var typed *hostedReportWriteError
		require.ErrorAs(t, complete, &typed)
		require.Same(t, failure, typed)

		bounded := stageReportWriteError(stageReport{
			Generation:     "g2",
			Staged:         1,
			Chunks:         4,
			Stopped:        "target key scan limit",
			NextAfter:      "doc-1",
			NextPruneAfter: "key-cursor-2",
		}, failure)
		require.EqualError(t, bounded, `generation "g2" staged 1 documents and 4 chunks and pruned 0 documents; stopped: target key scan limit; continue with -after doc-1; continue the rollback key scan with -prune-after key-cursor-2, but its report could not be written: `+failure.Error())
		require.ErrorIs(t, bounded, io.ErrClosedPipe)

		var stderr bytes.Buffer
		slog.New(slog.NewTextHandler(&stderr, nil)).Error("reindex", "error", errors.Join(errInjected, bounded))
		require.Contains(t, stderr.String(), errInjected.Error())
		require.Contains(t, stderr.String(), "-after doc-1")
		require.Contains(t, stderr.String(), "-prune-after key-cursor-2")
		require.Contains(t, stderr.String(), failure.Error())
	})

	t.Run("verify report write error", func(t *testing.T) {
		recorded := verifyReportWriteError(verifyReport{Generation: "g2", Passed: true, Recorded: true}, true, failure)
		require.EqualError(t, recorded, `generation "g2" passed verification and the result was recorded, but its report could not be written: `+failure.Error())
		require.ErrorIs(t, recorded, io.ErrClosedPipe)
		require.NotErrorIs(t, recorded, errNotVerified)

		preview := verifyReportWriteError(verifyReport{Generation: "g2", Passed: true}, false, failure)
		require.EqualError(t, preview, `generation "g2" passed verification, but its report could not be written: `+failure.Error())
		require.NotContains(t, preview.Error(), "recorded")

		failedApply := verifyReportWriteError(verifyReport{
			Generation: "g2",
			Passed:     false,
			Failures:   []string{"1 expected keys are missing from the target", "2 records in the target are outside the expected set"},
		}, true, failure)
		require.ErrorIs(t, failedApply, errNotVerified)
		require.ErrorIs(t, failedApply, io.ErrClosedPipe)
		require.EqualError(t, failedApply,
			errNotVerified.Error()+": 1 expected keys are missing from the target; 2 records in the target are outside the expected set\n"+
				`generation "g2" failed verification and any earlier approval was revoked, but its report could not be written: `+failure.Error())

		failedPreview := verifyReportWriteError(verifyReport{
			Generation: "g2",
			Passed:     false,
			Failures:   []string{"1 expected keys are missing from the target"},
		}, false, failure)
		require.ErrorIs(t, failedPreview, errNotVerified)
		require.ErrorIs(t, failedPreview, io.ErrClosedPipe)
		require.EqualError(t, failedPreview,
			errNotVerified.Error()+": 1 expected keys are missing from the target\n"+failure.Error())

		failedEmpty := verifyReportWriteError(verifyReport{Generation: "g2", Passed: false}, false, failure)
		require.ErrorIs(t, failedEmpty, errNotVerified)
		require.EqualError(t, failedEmpty, errNotVerified.Error()+"\n"+failure.Error())
	})

	t.Run("control and attest report write errors", func(t *testing.T) {
		require.EqualError(t, attestReportWriteError(true, failure),
			"the legacy target was attested, but its report could not be written: "+failure.Error())
		require.Same(t, failure, attestReportWriteError(false, failure))

		require.EqualError(t, freezeReportWriteError("g2", true, failure),
			`writers were frozen for generation "g2" and have settled, but the report could not be written: `+failure.Error())
		require.Same(t, failure, freezeReportWriteError("g2", false, failure))

		timeoutErr := errors.New("writers did not quiesce within the timeout: 0 jobs running, 1 deletions open; the freeze stays in force")
		joined := freezeTimeoutReportWriteError("g2", timeoutErr, failure)
		require.ErrorIs(t, joined, timeoutErr)
		require.ErrorIs(t, joined, io.ErrClosedPipe)
		require.EqualError(t, joined, timeoutErr.Error()+"\n"+`writers were frozen for generation "g2", but the report could not be written: `+failure.Error())

		require.EqualError(t, thawReportWriteError(true, failure),
			"writers were thawed, but the report could not be written: "+failure.Error())
		require.Same(t, failure, thawReportWriteError(false, failure))
	})

	t.Run("applied step errors", func(t *testing.T) {
		cause := errors.New("connection reset")

		unsettled := frozenStateError("g2", false, cause)
		require.EqualError(t, unsettled, `writers were frozen for generation "g2", but their state could not be read: connection reset`)
		require.ErrorIs(t, unsettled, cause)

		settled := frozenStateError("g2", true, cause)
		require.EqualError(t, settled, `writers were frozen for generation "g2" and have settled, but their state could not be read: connection reset`)
		require.ErrorIs(t, settled, cause)

		thawed := thawedStateError(cause)
		require.EqualError(t, thawed, "writers were thawed, but their state could not be read: connection reset")
		require.ErrorIs(t, thawed, cause)

		unfinished := verificationStoppedError("g2", false, cause)
		require.EqualError(t, unfinished, `generation "g2": any earlier approval was revoked, but verification did not finish: connection reset`)
		require.ErrorIs(t, unfinished, cause)
		require.NotErrorIs(t, unfinished, errNotVerified)

		unrecorded := verificationStoppedError("g2", true, cause)
		require.EqualError(t, unrecorded, `generation "g2" passed verification and any earlier approval was revoked, but the result could not be recorded: connection reset`)
		require.ErrorIs(t, unrecorded, cause)
		require.NotErrorIs(t, unrecorded, errNotVerified)

		failed := verificationFailedError("g2", true)
		require.EqualError(t, failed, `generation "g2" failed verification and any earlier approval was revoked: the target did not pass verification`)
		require.ErrorIs(t, failed, errNotVerified)
		require.Same(t, errNotVerified, verificationFailedError("g2", false))
	})
}

func TestStageReportWriteErrorNamesProgress(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		profile := h.profileFile("same.json", testProfile(sourceModel))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}
		opts := options{Generation: "g2", Profile: profile, TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true}

		err := h.runTo(opts, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, fmt.Sprintf(
			`generation "g2" staged 4 documents and %d chunks and pruned 0 documents, and staging is complete, but its report could not be written`,
			f.completedChunks()))

		rerun, rerunErr := h.run(opts)
		require.NoError(t, rerunErr)
		require.Equal(t, true, rerun["complete"])
		require.EqualValues(t, 4, rerun["current_documents"])
		require.EqualValues(t, 0, rerun["staged_documents"])
	})

	t.Run("bounded", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		profile := h.profileFile("same.json", testProfile(sourceModel))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}
		opts := defaultOptions()
		opts.Generation, opts.Profile, opts.TargetStore, opts.TargetIndex = "g2", profile, "pinecone", "quarry-g2"
		opts.Apply, opts.MaxDocuments = true, 1

		err := h.runTo(opts, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, `generation "g2" staged 1 documents`)
		require.NotContains(t, err.Error(), "staging is complete")

		rerun, rerunErr := h.run(opts)
		require.NoError(t, rerunErr)
		nextAfter, ok := rerun["next_after"].(string)
		require.True(t, ok)
		require.NotEmpty(t, nextAfter)
		require.ErrorContains(t, err, "; stopped: document limit; continue with -after "+nextAfter)
	})

	t.Run("partial", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		profile := h.profileFile("same.json", testProfile(sourceModel))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{accept: 10, err: failure}
		opts := options{Generation: "g2", Profile: profile, TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true}

		err := h.runTo(opts, out)
		requireReportWriteError(t, err, out, failure)
		require.Len(t, out.written, 10)
		require.ErrorContains(t, err, "staging is complete")
	})
}

func TestStageReportWriteErrorKeepsOutcome(t *testing.T) {
	t.Run("inconsistent", func(t *testing.T) {
		f := newFixture(t)
		_, execErr := f.pg.Pool.Exec(t.Context(), `UPDATE documents SET chunk_count=chunk_count+1 WHERE id=$1`, f.docs[0].ID)
		require.NoError(t, execErr)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		profile := h.profileFile("same.json", testProfile(sourceModel))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}
		opts := options{Generation: "g2", Profile: profile, TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true}

		err := h.runTo(opts, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, "1 documents declare a chunk count that differs from their stored chunks")
		require.ErrorContains(t, err, `generation "g2" staged 3 documents`)
		require.NotContains(t, err.Error(), "staging is complete")
	})

	t.Run("run-error", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		h.deps.newEmbedder = func(_ context.Context, profile domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
			return &failingAfterEmbedder{model: profile.Model, failAfter: 3, err: errInjected}, nil
		}
		profile := h.profileFile("other.json", testProfile("model-b"))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}
		opts := options{
			Generation:    "g2",
			Profile:       profile,
			TargetStore:   "pinecone",
			TargetIndex:   "quarry-g2",
			Apply:         true,
			MaxEmbedCalls: 10,
		}

		err := h.runTo(opts, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorIs(t, err, errInjected)
		require.ErrorContains(t, err, `generation "g2" staged `)
		require.ErrorContains(t, err, "; continue with -after ")
		require.NotContains(t, err.Error(), "staging is complete")
	})

	t.Run("unsupported", func(t *testing.T) {
		bare := newDoc("alpha", "note", "A completed bare document.")
		bare.Incarnation = uuid.NewString()
		tagged := newTaggedDoc("alpha", "report", "A tagged document whose attempt becomes unresolved.")
		f := newTaggedFixture(t, bare, tagged)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		// A concurrent vector mutation can begin after blockers() passes and before stager.run() scans.
		baseOpen := h.deps.open
		h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
			if spec.Generation == "g2" {
				if _, execErr := f.pg.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending=TRUE WHERE id=$1`, tagged.ID); execErr != nil {
					return nil, nil, "", execErr
				}
			}
			return baseOpen(ctx, spec)
		}
		profile := h.profileFile("same.json", testProfile(sourceModel))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}
		opts := options{Generation: "g2", Profile: profile, TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true}

		err := h.runTo(opts, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, "1 documents require a hosted vector target, have no determinable published vector attempt")
		require.ErrorContains(t, err, `generation "g2" staged 1 documents and 1 chunks and pruned 0 documents`)
		require.NotContains(t, err.Error(), "staging is complete")
	})
}

func TestVerifyReportWriteErrorKeepsOutcome(t *testing.T) {
	t.Run("recorded", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
		_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true, Quiesce: 0})
		require.NoError(t, err)

		apply := verifyOptions("g2")
		apply.Apply = true
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err = h.runTo(apply, out)
		requireReportWriteError(t, err, out, failure)
		require.NotErrorIs(t, err, errNotVerified)
		require.ErrorContains(t, err, `generation "g2" passed verification and the result was recorded, but its report could not be written`)

		row, rowErr := f.pg.Generation(t.Context(), "g2")
		require.NoError(t, rowErr)
		require.Equal(t, pgstore.StateVerified, row.State)

		actRep, actErr := h.run(options{Generation: "g2", Activate: true, Quiesce: 0})
		require.NoError(t, actErr)
		require.Equal(t, true, actRep["ready"])
		require.Empty(t, actRep["reasons"])
	})

	t.Run("preview", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		h.stagePinecone("g2", "quarry-g2", sourceModel, 0)

		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err := h.runTo(verifyOptions("g2"), out)
		requireReportWriteError(t, err, out, failure)
		require.NotErrorIs(t, err, errNotVerified)
		require.ErrorContains(t, err, `generation "g2" passed verification, but its report could not be written`)
		require.NotContains(t, err.Error(), "recorded")

		row, rowErr := f.pg.Generation(t.Context(), "g2")
		require.NoError(t, rowErr)
		require.Equal(t, pgstore.StateStaging, row.State)
	})

	t.Run("failed-apply", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
		_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true, Quiesce: 0})
		require.NoError(t, err)

		apply := verifyOptions("g2")
		apply.Apply = true
		_, err = h.run(apply)
		require.NoError(t, err)
		row, rowErr := f.pg.Generation(t.Context(), "g2")
		require.NoError(t, rowErr)
		require.Equal(t, pgstore.StateVerified, row.State)

		missingID := string(f.chunks[f.docs[0].ID][1].ID)
		require.NoError(t, h.stores.index("quarry-g2").DeleteVectorsByID(t.Context(), []string{missingID}))

		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err = h.runTo(apply, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorIs(t, err, errNotVerified)
		require.ErrorContains(t, err, "1 expected keys are missing from the target")
		require.ErrorContains(t, err, `generation "g2" failed verification and any earlier approval was revoked, but its report could not be written`)

		row, rowErr = f.pg.Generation(t.Context(), "g2")
		require.NoError(t, rowErr)
		require.Equal(t, pgstore.StateStaging, row.State)
	})

	t.Run("failed-preview", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		h.attestSource()
		h.stagePinecone("g2", "quarry-g2", sourceModel, 0)

		missingID := string(f.chunks[f.docs[0].ID][1].ID)
		require.NoError(t, h.stores.index("quarry-g2").DeleteVectorsByID(t.Context(), []string{missingID}))

		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err := h.runTo(verifyOptions("g2"), out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorIs(t, err, errNotVerified)
		require.ErrorContains(t, err, "1 expected keys are missing from the target")
		require.NotContains(t, err.Error(), "earlier approval was revoked")
		require.NotContains(t, err.Error(), "was recorded")
		require.True(t, strings.HasSuffix(err.Error(), "\n"+failure.Error()), err.Error())
	})
}

func TestControlReportWriteErrorNamesChange(t *testing.T) {
	t.Run("freeze", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err := h.runTo(options{Generation: "g2", Freeze: true, Apply: true, Quiesce: 0}, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, `writers were frozen for generation "g2" and have settled, but the report could not be written`)

		state, stateErr := f.pg.VectorState(t.Context())
		require.NoError(t, stateErr)
		require.True(t, state.Frozen)
		require.Equal(t, "g2", state.FreezeGeneration)
	})

	t.Run("freeze-timeout", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		_, err := f.pg.Pool.Exec(t.Context(), `UPDATE document_deletion_activation SET activated_at=clock_timestamp()`)
		require.NoError(t, err)

		target := f.docs[0]
		var incarnation string
		require.NoError(t, f.pg.Pool.QueryRow(t.Context(), `SELECT COALESCE(incarnation,id)::text FROM documents WHERE id=$1`, target.ID).Scan(&incarnation))
		err = f.pg.DeleteWithCleanup(t.Context(), domain.DocumentID(target.ID), domain.DeleteOperations{
			ExpectedIncarnation: incarnation,
			LegacyNamespace:     func(context.Context, string) error { return nil },
			LegacyVectors:       func(context.Context, string) error { return errors.New("provider outage") },
		})
		require.ErrorContains(t, err, "provider outage")

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}
		opts := defaultOptions()
		opts.Generation, opts.Freeze, opts.Apply, opts.Quiesce = "g2", true, true, 0

		err = execute(ctx, h.deps, opts, out, 10*time.Millisecond)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, fmt.Sprintf("writers did not quiesce within the timeout: 0 jobs running, 1 deletions open (%s); the freeze stays in force", target.ID))
		require.ErrorContains(t, err, `writers were frozen for generation "g2", but the report could not be written`)

		state, stateErr := f.pg.VectorState(t.Context())
		require.NoError(t, stateErr)
		require.True(t, state.Frozen)
		require.Equal(t, "g2", state.FreezeGeneration)
	})

	t.Run("thaw", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true, Quiesce: 0})
		require.NoError(t, err)

		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err = h.runTo(options{Thaw: true, Apply: true}, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, "writers were thawed, but the report could not be written")

		state, stateErr := f.pg.VectorState(t.Context())
		require.NoError(t, stateErr)
		require.False(t, state.Frozen)
	})

	t.Run("attest", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		profile := h.profileFile("source.json", testProfile(sourceModel))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err := h.runTo(options{Attest: true, Apply: true, Profile: profile}, out)
		requireReportWriteError(t, err, out, failure)
		require.ErrorContains(t, err, "the legacy target was attested, but its report could not be written")

		row, rowErr := f.pg.Generation(t.Context(), domain.LegacyGeneration)
		require.NoError(t, rowErr)
		require.NotNil(t, row)
		require.Equal(t, pgstore.OriginAttested, row.Origin)
	})

	t.Run("previews", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		profile := h.profileFile("source.json", testProfile(sourceModel))

		for _, tc := range []struct {
			name string
			opts options
		}{
			{name: "freeze", opts: options{Generation: "g2", Freeze: true}},
			{name: "thaw", opts: options{Thaw: true}},
			{name: "attest", opts: options{Attest: true, Profile: profile}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
				out := &hostedReportWriter{err: failure}
				err := h.runTo(tc.opts, out)
				requireReportWriteError(t, err, out, failure)
				require.EqualError(t, err, failure.Error())
			})
		}

		state, stateErr := f.pg.VectorState(t.Context())
		require.NoError(t, stateErr)
		require.False(t, state.Frozen)
		row, rowErr := f.pg.Generation(t.Context(), domain.LegacyGeneration)
		require.NoError(t, rowErr)
		require.Nil(t, row)
	})

	t.Run("inventory", func(t *testing.T) {
		f := newFixture(t)
		h := newHarness(t, f, "postgres")
		profile := h.profileFile("target.json", testProfile("model-b"))
		failure := &hostedReportWriteError{cause: io.ErrClosedPipe}
		out := &hostedReportWriter{err: failure}

		err := h.runTo(options{Generation: "g2", Profile: profile}, out)
		requireReportWriteError(t, err, out, failure)
		require.EqualError(t, err, failure.Error())
	})
}
