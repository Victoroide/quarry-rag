package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// errLateVectorOutcome reports a confirmed request whose claim expired before its outcome was stored.
var errLateVectorOutcome = fmt.Errorf("vector request confirmed, but its outcome was stored too late: %w", context.DeadlineExceeded)

// CheckPublication returns a permanent error when neither this attempt nor a later one with the same settings can
// publish the document. Only untagged documents can be in this state, because all their attempts write the same
// vector IDs. The record of an unknown result is never removed, so the answer stays true for this incarnation.
//
// An attempt with a manifest writes other IDs, which a late write cannot change. A late delete selects the vectors
// of the document by their metadata and can remove those too.
//
// Another worker can use manifests while this one does not. The claim gives such a worker the job first, see
// manifestHeadStart.
func (c *Client) CheckPublication(ctx context.Context, job domain.Job) error {
	if job.ScopedVectors {
		return nil
	}
	var unknown, deleteUnknown bool
	// The lock waits for an outcome that another session is storing. A claim that has ended counts as unknown,
	// because its outcome does not count any more.
	err := c.Pool.QueryRow(ctx, `SELECT vector_mutation_uncertain OR ended,vector_delete_uncertain OR (ended AND vector_mutation_deletes)
		FROM (SELECT vector_mutation_uncertain,vector_delete_uncertain,vector_mutation_deletes,
			vector_mutation_pending AND vector_mutation_until<=clock_timestamp() AS ended
			FROM documents WHERE id=$1 AND COALESCE(incarnation,id)=$2 FOR SHARE) d`,
		job.Document.ID, job.Incarnation).Scan(&unknown, &deleteUnknown)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil // The document was deleted or replaced, and the next state change of the job reports that.
	case err != nil:
		return fmt.Errorf("postgres: check vector publication: %w", err)
	case deleteUnknown:
		return domain.Permanent(fmt.Errorf("%w: an earlier vector delete has no known result; delete the document and upload it under a new ID", domain.ErrVectorTargetUnresolved))
	case unknown && job.RevisionID == "":
		return domain.Permanent(fmt.Errorf("%w: an earlier vector write has no known result; delete the document and upload it under a new ID, or with Pinecone send it again to a worker with HOSTED_VECTOR_MANIFEST=true", domain.ErrVectorTargetUnresolved))
	}
	return nil
}

// MutateJobVectors binds the job to each dispatched vector request.
func (c *Client) MutateJobVectors(ctx context.Context, job domain.Job, mutate func(context.Context) error) error {
	if !job.ScopedVectors {
		ctx = domain.WithVectorIncarnation(ctx, job.Incarnation)
	}
	dispatch := func(ctx context.Context, deletes bool, call func(context.Context) error) error {
		return c.mutateJobVectors(ctx, job, deletes, call)
	}
	return mutate(domain.WithVectorDispatch(domain.TrackVectorMutation(ctx), dispatch))
}

func (c *Client) mutateJobVectors(ctx context.Context, job domain.Job, deletes bool, mutate func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	claim := uuid.NewString()
	if err := c.claimJobVectorMutation(ctx, job, claim, deadline, deletes); err != nil {
		return err
	}

	callErr := ctx.Err()
	sent := callErr == nil
	unknown := false
	if sent {
		callErr = mutate(domain.TrackVectorMutation(ctx))
		unknown = domain.VectorMutationUncertain(callErr)
	}
	expired, err := c.endJobVectorMutation(ctx, job, claim, sent, unknown)
	if expired && callErr == nil {
		// Another request for the document may have started since the claim expired, also one that left the claim
		// in the row. So the confirmation does not count, and the attempt ends like one whose request timed out.
		err = errLateVectorOutcome
	}
	// An expired claim does not show that the job is lost. The next state change of the job checks the lease.
	return errors.Join(callErr, err)
}

// endJobVectorMutation stores the outcome of a claim and clears it, also after the end of ctx. It reports whether the claim
// of a request had expired. Without a request, sent is false and nothing becomes unknown. A claim of another request
// stays, and the error is then ErrJobNotOwned.
func (c *Client) endJobVectorMutation(ctx context.Context, job domain.Job, claim string, sent, unknown bool) (expired bool, err error) {
	checkpointCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	// The token is compared after the lock. In the condition of the locking read, it would skip a row whose claim is
	// still being committed, instead of waiting for it.
	err = c.Pool.QueryRow(checkpointCtx, `WITH owned AS MATERIALIZED (
		SELECT id,vector_mutation_claim,vector_mutation_until FROM documents
		WHERE id=$1 AND COALESCE(incarnation,id)=$2 FOR UPDATE
	), outcome AS MATERIALIZED (
		SELECT id,$5 AND vector_mutation_until<=clock_timestamp() AS expired FROM owned WHERE vector_mutation_claim=$3
	) UPDATE documents d SET vector_mutation_pending=FALSE,vector_mutation_claim=NULL,vector_mutation_until=NULL,
		vector_mutation_uncertain=d.vector_mutation_uncertain OR $4 OR outcome.expired,
		vector_delete_uncertain=d.vector_delete_uncertain OR (d.vector_mutation_deletes AND ($4 OR outcome.expired)),
		vector_mutation_deletes=FALSE
		FROM outcome WHERE d.id=outcome.id RETURNING outcome.expired`, job.Document.ID, job.Incarnation, claim, unknown, sent).Scan(&expired)
	if errors.Is(err, pgx.ErrNoRows) {
		err = domain.ErrJobNotOwned
	}
	return expired, err
}

func (c *Client) claimJobVectorMutation(ctx context.Context, job domain.Job, claim string, deadline time.Time, deletes bool) error {
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackIngestTx(ctx, tx)
	if lockErr := lockLiveJob(ctx, tx, job); lockErr != nil {
		return lockErr
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	tag, err := tx.Exec(ctx, `UPDATE documents d SET
		vector_mutation_uncertain=d.vector_mutation_uncertain OR d.vector_mutation_pending,
		vector_delete_uncertain=d.vector_delete_uncertain OR (d.vector_mutation_pending AND d.vector_mutation_deletes),
		vector_mutation_pending=TRUE,vector_mutation_deletes=$4,vector_mutation_claim=$2,
		vector_mutation_until=clock_timestamp()+make_interval(secs=>$3)
		WHERE d.id=$1 AND (d.vector_mutation_until IS NULL OR d.vector_mutation_until<=clock_timestamp())
		AND EXISTS (SELECT 1 FROM ingest_jobs j WHERE j.document_id=d.id AND j.lease_until>clock_timestamp())
		AND NOT document_deletion_reserved(d.id)`,
		job.Document.ID, claim, remaining.Seconds(), deletes)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrJobNotOwned
	}
	err = tx.Commit(ctx)
	if sqlMutationUnconfirmed(err) {
		// The commit can still take effect. It holds the document until it ends, so clearing the claim waits for it.
		_, _ = c.endJobVectorMutation(ctx, job, claim, false, false)
	}
	return err
}

// settleExpiredVectorMutation retires an abandoned claim while the caller holds the document lock.
func settleExpiredVectorMutation(ctx context.Context, tx pgx.Tx, id domain.DocumentID) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE documents SET vector_mutation_pending=FALSE,
		vector_mutation_claim=NULL,vector_mutation_until=NULL,vector_mutation_deletes=FALSE,
		vector_mutation_uncertain=TRUE,vector_delete_uncertain=vector_delete_uncertain OR vector_mutation_deletes
		WHERE id=$1 AND vector_mutation_pending AND vector_mutation_until<=clock_timestamp()`, id)
	return tag.RowsAffected() == 1, err
}
