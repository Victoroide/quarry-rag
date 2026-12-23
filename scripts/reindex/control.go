package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/jackc/pgx/v5/pgconn"
)

type controlReport struct {
	Action           string           `json:"action"`
	Generation       string           `json:"generation,omitempty"`
	Applied          bool             `json:"applied"`
	Active           string           `json:"active_generation"`
	Frozen           bool             `json:"frozen"`
	FreezeGeneration string           `json:"freeze_generation,omitempty"`
	Quiesce          *pgstore.Quiesce `json:"quiesce,omitempty"`
	Ready            *bool            `json:"ready,omitempty"`
	Reasons          []string         `json:"reasons,omitempty"`
	// BaselineCompared is set to false for an approval without a baseline.
	BaselineCompared *bool       `json:"baseline_compared,omitempty"`
	SourceLost       *sourceLoss `json:"source_lost,omitempty"`

	HostedManifestCutover *pgstore.HostedManifestCutoverCounts `json:"hosted_manifest_cutover,omitempty"`
	Settlement            *settlementReport                    `json:"settlement,omitempty"`
}

var (
	errActivationNotReady    = errors.New("the generation is not ready for activation")
	errActivationCorpusLimit = errors.New("activation exceeds -max-documents, so the corpus digest cannot be proven")
)

func hostedActivationReportWriteError(refusal error, reasons []string, encodeErr error) error {
	return errors.Join(fmt.Errorf("%w: %s", refusal, strings.Join(reasons, "; ")), encodeErr)
}

func freezeReportWriteError(generation string, applied bool, err error) error {
	if applied {
		return fmt.Errorf("writers were frozen for generation %q and have settled, but the report could not be written: %w", generation, err)
	}
	return err
}

// frozenStateError names the freeze that -freeze -apply already committed when a later read fails.
func frozenStateError(generation string, settled bool, err error) error {
	if settled {
		return fmt.Errorf("writers were frozen for generation %q and have settled, but their state could not be read: %w", generation, err)
	}
	return fmt.Errorf("writers were frozen for generation %q, but their state could not be read: %w", generation, err)
}

// thawedStateError names the thaw that -thaw -apply already committed when the state read fails.
func thawedStateError(err error) error {
	return fmt.Errorf("writers were thawed, but their state could not be read: %w", err)
}

func freezeTimeoutReportWriteError(generation string, timeoutErr, encodeErr error) error {
	return errors.Join(timeoutErr, fmt.Errorf("writers were frozen for generation %q, but the report could not be written: %w", generation, encodeErr))
}

func thawReportWriteError(applied bool, err error) error {
	if applied {
		return fmt.Errorf("writers were thawed, but the report could not be written: %w", err)
	}
	return err
}

func (d deps) reportHostedManifestCutover(ctx context.Context, rep *controlReport) (bool, error) {
	counts, err := d.pg.HostedManifestCutoverCounts(ctx)
	if err != nil {
		rep.HostedManifestCutover = nil
		return false, err
	}
	rep.HostedManifestCutover = &counts
	if counts == (pgstore.HostedManifestCutoverCounts{}) {
		return false, nil
	}
	rep.Reasons = append(rep.Reasons, fmt.Sprintf(
		"drain hosted work on the original source before activation (writing: %d, active: %d, retired: %d, cleanups: %d)",
		counts.Writing, counts.Active, counts.Retired, counts.Cleanups))
	return true, nil
}

func (d deps) state(ctx context.Context, rep *controlReport) error {
	state, err := d.pg.VectorState(ctx)
	if err != nil {
		return err
	}
	rep.Active, rep.Frozen, rep.FreezeGeneration = state.Active, state.Frozen, state.FreezeGeneration
	return nil
}

// freeze pauses every writer and, with -apply, waits until in-flight writes have settled.
func (d deps) freeze(ctx context.Context, opts options, out io.Writer, poll time.Duration) error {
	rep := controlReport{Action: string(actionFreeze), Generation: opts.Generation}
	if opts.Apply {
		d.settleBeforeFreeze(ctx, &rep)
		if err := d.pg.FreezeWriters(ctx, opts.Generation); err != nil {
			return err
		}
		rep.Applied = true
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			quiesce, err := d.pg.WriterQuiesce(ctx, opts.Quiesce)
			if err != nil && ctx.Err() == nil {
				return frozenStateError(opts.Generation, false, err)
			}
			if err == nil {
				rep.Quiesce = &quiesce
				if quiesce.Quiet() {
					break
				}
			}
			select {
			case <-ctx.Done():
				_ = d.state(context.WithoutCancel(ctx), &rep)
				var last pgstore.Quiesce
				if rep.Quiesce != nil {
					last = *rep.Quiesce
				}
				timeoutErr := fmt.Errorf("writers did not quiesce within the timeout: %d jobs running%s, %d deletions open%s; the freeze stays in force",
					last.RunningJobs, pgstore.FormatUncommittedJobs(last.UncommittedJobs), last.OpenDeletions, pgstore.FormatOpenDeletions(last.OpenDeletions, last.OpenDeletionIDs))
				if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
					return freezeTimeoutReportWriteError(opts.Generation, timeoutErr, encodeErr)
				}
				return timeoutErr
			case <-timer.C:
				timer.Reset(poll)
			}
		}
	}
	if err := d.state(ctx, &rep); err != nil {
		if rep.Applied {
			return frozenStateError(opts.Generation, true, err)
		}
		return err
	}
	if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
		return freezeReportWriteError(opts.Generation, rep.Applied, encodeErr)
	}
	return nil
}

func (d deps) thaw(ctx context.Context, opts options, out io.Writer) error {
	rep := controlReport{Action: string(actionThaw)}
	if opts.Apply {
		if err := d.pg.ThawWriters(ctx); err != nil {
			return err
		}
		rep.Applied = true
	}
	if err := d.state(ctx, &rep); err != nil {
		if rep.Applied {
			return thawedStateError(err)
		}
		return err
	}
	if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
		return thawReportWriteError(rep.Applied, encodeErr)
	}
	return nil
}

// corpusDigest identifies the exact set and revisions of the eligible documents.
func corpusDigest(ctx context.Context, c corpus, opts options) (string, error) {
	h := sha256.New()
	after := ""
	for remaining := opts.MaxDocuments; remaining > 0; {
		limit := min(opts.Page, remaining)
		revisions, err := c.DocumentRevisions(ctx, after, limit)
		if err != nil {
			return "", err
		}
		for _, rev := range revisions {
			after = rev.ID
			_, _ = fmt.Fprintf(h, "%s|%s\n", rev.ID, rev.Revision)
		}
		if len(revisions) < limit {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		remaining -= len(revisions)
	}
	more, err := c.HasDocumentsAfter(ctx, after)
	if err != nil {
		return "", err
	}
	if more {
		return "", errActivationCorpusLimit
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func appendActivationQuiesceReasons(rep *controlReport, q pgstore.Quiesce, window time.Duration) {
	if q.Frozen && rep.FreezeGeneration == rep.Generation && !q.Settled {
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("the freeze is still settling; wait %s after freezing", window))
	}
	if q.RunningJobs > 0 {
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("%d in-flight jobs%s must finish before activation",
			q.RunningJobs, pgstore.FormatUncommittedJobs(q.UncommittedJobs)))
	}
	if q.OpenDeletions > 0 {
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("%d open deletions%s must finish before activation",
			q.OpenDeletions, pgstore.FormatOpenDeletions(q.OpenDeletions, q.OpenDeletionIDs)))
	}
}

func setActivationReadiness(rep *controlReport, snapshot pgstore.ActivationReadiness, window time.Duration) {
	rep.Active, rep.Frozen, rep.FreezeGeneration = snapshot.Active, snapshot.Quiesce.Frozen, snapshot.FreezeGeneration
	rep.Quiesce = &snapshot.Quiesce
	rep.Reasons = rep.Reasons[:0]
	if snapshot.Active == rep.Generation {
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("generation %q is already active", snapshot.Active))
		return
	}
	if snapshot.TargetState != pgstore.StateVerified {
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("the generation is %s; it must be verified", snapshot.TargetState))
	} else if snapshot.PendingWrite {
		rep.Reasons = append(rep.Reasons, "the generation has an unconfirmed target write")
	}
	if !rep.Frozen || rep.FreezeGeneration != rep.Generation {
		rep.Reasons = append(rep.Reasons, "writers are not frozen for this generation")
	}
	appendActivationQuiesceReasons(rep, snapshot.Quiesce, window)
}

// activationDigest proves the corpus against the verification for the same
// writer freeze and active source on both sides of the paged scan.
func (d deps) activationDigest(ctx context.Context, opts options, rep *controlReport) (string, error) {
	initial, err := d.pg.ReadActivationReadiness(ctx, opts.Generation, opts.Quiesce)
	if err != nil {
		return "", err
	}
	setActivationReadiness(rep, initial, opts.Quiesce)
	if len(rep.Reasons) != 0 {
		return "", nil
	}
	digest, err := corpusDigest(ctx, d.pg, opts)
	if err != nil {
		return "", err
	}
	latest, err := d.pg.ReadActivationReadiness(ctx, opts.Generation, opts.Quiesce)
	if err != nil {
		return "", err
	}
	setActivationReadiness(rep, latest, opts.Quiesce)
	if len(rep.Reasons) != 0 {
		return "", nil
	}
	switch {
	case initial.Active != latest.Active || initial.FrozenAt == nil || latest.FrozenAt == nil ||
		!latest.FrozenAt.Equal(*initial.FrozenAt):
		rep.Reasons = append(rep.Reasons, "the writer freeze changed during the corpus scan. Retry activation")
	case latest.CorpusDigest != digest:
		rep.Reasons = append(rep.Reasons, "the corpus changed since verification")
	}
	return digest, nil
}

// activate pins every replica to a verified generation under the freeze. Traffic
// moves only when the operator deploys replicas that name the generation.
func (d deps) activate(ctx context.Context, opts options, out io.Writer) error {
	rep := controlReport{Action: string(actionActivate), Generation: opts.Generation, Reasons: []string{}}
	var fence *pgstore.GenerationFence
	if opts.Apply {
		var err error
		fence, err = d.pg.FenceGeneration(ctx, opts.Generation)
		if err != nil {
			return err
		}
		defer fence.Close(ctx)
	}
	row, err := d.pg.Generation(ctx, opts.Generation)
	if err != nil {
		return err
	}
	if row == nil {
		return fmt.Errorf("generation %q is not registered", opts.Generation)
	}
	if row.Store == "postgres" {
		blocked, countErr := d.reportHostedManifestCutover(ctx, &rep)
		if countErr != nil {
			return countErr
		}
		if blocked {
			if stateErr := d.state(ctx, &rep); stateErr != nil {
				return stateErr
			}
			ready := false
			rep.Ready = &ready
			if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
				return hostedActivationReportWriteError(errActivationNotReady, rep.Reasons, encodeErr)
			}
			return errActivationNotReady
		}
	}
	digest, err := d.activationDigest(ctx, opts, &rep)
	if err != nil {
		return err
	}
	if rep.SourceLost, err = approvedSourceLoss(row); err != nil {
		return err
	}
	if rep.SourceLost != nil {
		rep.BaselineCompared = new(bool)
		if len(rep.Reasons) == 0 {
			reason, confirmErr := d.confirmSourceLoss(ctx, d.resolve(opts).live, row)
			if confirmErr != nil {
				return confirmErr
			}
			if reason != "" {
				rep.Reasons = append(rep.Reasons, reason)
			}
		}
	}
	ready := len(rep.Reasons) == 0
	rep.Ready = &ready
	if !ready {
		notReadyErr := fmt.Errorf("%w: %s", errActivationNotReady, strings.Join(rep.Reasons, "; "))
		if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
			return errors.Join(notReadyErr, encodeErr)
		}
		return notReadyErr
	}
	if opts.Apply {
		if row.Store == "pinecone" {
			_, closeTarget, _, openErr := d.openBound(ctx, targetSpec{Store: row.Store, Target: row.Target, Generation: row.Name, Dimensions: row.Profile.Dimensions}, row.Host)
			if openErr != nil {
				return fmt.Errorf("open the target for activation: %w", openErr)
			}
			defer closeTarget()
		}
		if err = fence.Activate(ctx, digest, opts.Quiesce); err != nil {
			ready = false
			hostedGuard := false
			var refusal *pgstore.ActivationQuiesceError
			var pgErr *pgconn.PgError
			switch {
			case errors.As(err, &refusal):
				rep.Quiesce = &refusal.Quiesce
				appendActivationQuiesceReasons(&rep, refusal.Quiesce, refusal.Window)
			case row.Store == "postgres" && errors.As(err, &pgErr) && pgErr.Code == "55000" &&
				pgErr.ConstraintName == "hosted_manifest_cutover_guard":
				hostedGuard = true
				if blocked, _ := d.reportHostedManifestCutover(ctx, &rep); !blocked {
					rep.Reasons = append(rep.Reasons, "hosted manifest work blocked activation; check the original source before retrying")
				}
			default:
				rep.Reasons = append(rep.Reasons, "activation was not confirmed; check the active generation before retrying")
			}
			if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
				if hostedGuard {
					return hostedActivationReportWriteError(err, rep.Reasons, encodeErr)
				}
				return errors.Join(err, encodeErr)
			}
			return err
		}
		rep.Applied = true
		rep.Active = opts.Generation
		rep.Reasons = []string{}
	}
	if err = json.NewEncoder(out).Encode(rep); err != nil {
		if rep.Applied {
			return fmt.Errorf("generation %q was activated, but its report could not be written: %w", opts.Generation, err)
		}
		return err
	}
	return nil
}
