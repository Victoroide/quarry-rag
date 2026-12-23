package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrAdmissionBusy indicates that maintenance could not pause the admission in time.
var ErrAdmissionBusy = errors.New("postgres: a writer freeze, another maintenance command or many uploads kept the admission busy; run the command again after the freeze or with fewer uploads")

// admissionPause bounds one pause of the admission.
type admissionPause struct {
	// wait bounds the attempts to take the admission lock, one every step.
	wait, step time.Duration
	// hold bounds the work under the lock.
	hold time.Duration
	// grace is added to hold for the limit that PostgreSQL enforces itself.
	grace time.Duration
}

var maintenancePause = admissionPause{wait: 5 * time.Second, step: 10 * time.Millisecond, hold: 5 * time.Second, grace: time.Second}

// WithAdmissionPaused runs work while no document can be accepted: a missing or failed
// document stays as it is until work returns. Uploads wait for the lock meanwhile and
// then continue, so work must be short. Its context ends after five seconds.
//
// Lock order: every other path that needs both takes the admission lock before the
// vector_state row. Without the durable writer barrier, a maintenance command holds that
// row for its whole run, so that a freeze waits for it, and can only take the admission
// lock second. A freeze that already has the admission lock waits for the command. This
// method therefore never waits in the lock queue: it tries for five seconds and returns
// ErrAdmissionBusy, and the freeze continues when the command ends.
//
// The lock belongs to a transaction on a session of its own. PostgreSQL releases it when
// the session ends, and ends the session itself after six seconds, also when this process
// or its network is gone. An error after a successful work means that the lock was lost
// before work returned.
func (c *Client) WithAdmissionPaused(ctx context.Context, work func(context.Context) error) error {
	return c.withAdmissionPaused(ctx, maintenancePause, work)
}

func (c *Client) withAdmissionPaused(ctx context.Context, limits admissionPause, work func(context.Context) error) error {
	// The lock must not take a pooled connection that work needs.
	conn, err := connectDedicated(ctx, c.Pool.Config().ConnConfig)
	if err != nil {
		return fmt.Errorf("postgres: open admission pause: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limits.grace)
		defer cancel()
		endDedicatedSession(cleanupCtx, conn)
	}()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("postgres: begin admission pause: %w", err)
	}
	defer func() {
		// The end of the session releases the lock too, but only after Close has returned.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limits.grace)
		defer cancel()
		_ = tx.Rollback(cleanupCtx)
	}()
	if _, err = tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout', $1, true)`,
		fmt.Sprintf("%dms", (limits.hold+limits.grace).Milliseconds())); err != nil {
		return fmt.Errorf("postgres: limit admission pause: %w", err)
	}
	if lockErr := tryAdmissionLock(ctx, tx, limits); lockErr != nil {
		return lockErr
	}

	workCtx, cancel := context.WithTimeout(ctx, limits.hold)
	defer cancel()
	if err = work(workCtx); err != nil {
		if ctx.Err() == nil && workCtx.Err() != nil {
			return fmt.Errorf("postgres: the work did not end within %s, the limit for pausing uploads: %w", limits.hold, err)
		}
		return err
	}
	releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), limits.grace)
	defer cancelRelease()
	if err = tx.Commit(releaseCtx); err != nil {
		return fmt.Errorf("postgres: admission was not paused until the end of the work: %w", err)
	}
	return nil
}

// tryAdmissionLock takes the admission lock without ever queueing for it.
func tryAdmissionLock(ctx context.Context, tx pgx.Tx, limits admissionPause) error {
	deadline := time.Now().Add(limits.wait)
	for {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, ingestAdmissionLock).Scan(&locked); err != nil {
			return fmt.Errorf("postgres: pause admission: %w", err)
		}
		if locked {
			return nil
		}
		if time.Until(deadline) <= 0 {
			return ErrAdmissionBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(limits.step):
		}
	}
}
