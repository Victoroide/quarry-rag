package postgres

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireWaitingJob checks that no lease is stored and that no attempt counts.
func requireWaitingJob(t *testing.T, c *Client, id string) {
	t.Helper()
	var state string
	var attempts int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT state,attempts FROM ingest_jobs WHERE document_id=$1`, id).Scan(&state, &attempts))
	require.Equal(t, "pending", state)
	require.Zero(t, attempts)
}

func TestClaimThatEndsAtTheTenantLeavesNoLease(t *testing.T) {
	parallelDatabaseTest(t)
	f := newOwnedFixture(t)
	id := f.acceptOwned(t, f.owner, "", "")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	trace := &writerFaultTrace{
		match:  func(sql string) bool { return strings.Contains(sql, "grant_catalog_document_tenant") },
		before: func(context.Context, *pgx.Conn) { stop() },
	}
	c := writerFaultClient(t, f.c, trace, nil)
	job, err := c.ClaimJob(ctx, "stopped", time.Minute, 5)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, job)
	requireWaitingJob(t, f.c, id)

	job, err = c.ClaimJob(t.Context(), "replacement", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, 1, job.Attempts)
	require.Equal(t, f.owner.TenantID, job.Tenant)
}

func isCommit(sql string) bool { return strings.EqualFold(sql, "commit") }

// holdAnswer returns another client of the database of owner, and the answer that it waits for.
func holdAnswer(t *testing.T, owner *Client, match func(sql string) bool) (*Client, *pgtest.HeldAnswer) {
	t.Helper()
	var answer *pgtest.HeldAnswer
	c, err := NewClient(t.Context(), owner.Pool.Config().ConnString(), func(config *pgxpool.Config) { answer = pgtest.HoldAnswer(config, match) })
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)
	return c, answer
}

func TestStopBetweenTheCommitOfAClaimAndItsAnswer(t *testing.T) {
	parallelDatabaseTest(t)
	owner := jobsDatabase(t)
	id := jobsAccept(t, owner, "stopped")
	c, answer := holdAnswer(t, owner, isCommit)

	w := worker.New(c, nil, nil, worker.Options{Owner: "stopped", Workers: 1, MaxAttempts: 5, Lease: time.Minute, JobTimeout: time.Minute, PollInterval: time.Minute})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	w.Start(ctx)
	select {
	case <-answer.Sent():
	case <-time.After(30 * time.Second):
		t.Fatal("no claim was committed")
	}
	stop()
	answer.Release()
	w.Shutdown()
	requireWaitingJob(t, owner, string(id))
}

// requireLostClaimCleared runs the claims of prepare in both cases: the row is free again, and another one has it.
func requireLostClaimCleared(t *testing.T, owner *Client, match func(sql string) bool, prepare func(t *testing.T, c *Client) pgtest.LostClaim) {
	t.Helper()
	for name, taken := range map[string]bool{"the row is free again": false, "another one keeps the row": true} {
		t.Run(name, func(t *testing.T) {
			c, answer := holdAnswer(t, owner, match)
			prepare(t, c).RequireCleared(t, owner.Pool.Pool, answer, taken)
		})
	}
}

// requireClaimClearedAfterCommit runs the claim of prepare and ends it while its commit still runs.
func requireClaimClearedAfterCommit(t *testing.T, owner *Client, prepare func(t *testing.T, c *Client) pgtest.LostClaim) {
	t.Helper()
	t.Run("its commit still runs", func(t *testing.T) {
		c, err := NewClient(t.Context(), owner.Pool.Config().ConnString(), pgtest.KeepCommits)
		require.NoError(t, err)
		t.Cleanup(c.Pool.Close)
		prepare(t, c).RequireClearedAfterCommit(t, owner.Pool.Pool)
	})
}

func TestVectorRequestWithoutTheAnswerToItsClaim(t *testing.T) {
	parallelDatabaseTest(t)
	owner := jobsDatabase(t)
	prepare := func(t *testing.T, c *Client) pgtest.LostClaim {
		id := jobsAccept(t, owner, t.Name())
		job, err := owner.ClaimJob(t.Context(), "worker", time.Minute, 5)
		require.NoError(t, err)
		return pgtest.LostClaim{
			Run: func(ctx context.Context) error {
				return c.mutateJobVectors(ctx, *job, false, func(context.Context) error { return errors.New("a request was sent") })
			},
			Again: func(ctx context.Context) error {
				requireMutationState(ctx, t, owner, id, false, false)
				err := owner.mutateJobVectors(ctx, *job, false, func(context.Context) error { return nil })
				return errors.Join(err, owner.CheckPublication(ctx, *job))
			},
			Table:  "documents",
			Key:    "id",
			Row:    string(id),
			Column: "vector_mutation_claim",
		}
	}
	requireLostClaimCleared(t, owner, isCommit, prepare)
	t.Run("its time limit has passed", func(t *testing.T) {
		c, answer := holdAnswer(t, owner, isCommit)
		claim := prepare(t, c)
		claim.Expire = expireVectorMutation
		claim.RequireCleared(t, owner.Pool.Pool, answer, false)
	})
	requireClaimClearedAfterCommit(t, owner, prepare)
}

const expireVectorMutation = `UPDATE documents SET vector_mutation_until=clock_timestamp()-interval '1 second' WHERE id=$1`

// endedCommit ends the caller after the answer to its first commit.
type endedCommit struct {
	end   func()
	ended atomic.Bool
}

type committing struct{}

func (*endedCommit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, committing{}, isCommit(data.SQL))
}

func (e *endedCommit) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if commit, _ := ctx.Value(committing{}).(bool); commit && e.ended.CompareAndSwap(false, true) {
		e.end()
	}
}

func TestTimeLimitBetweenAClaimAndItsVectorRequestLeavesNothingUnknown(t *testing.T) {
	parallelDatabaseTest(t)
	owner := jobsDatabase(t)
	id := jobsAccept(t, owner, "not sent")
	job, err := owner.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trace := &endedCommit{end: func() {
		_, expireErr := owner.Pool.Exec(t.Context(), expireVectorMutation, id)
		assert.NoError(t, expireErr)
		cancel()
	}}
	c, err := NewClient(t.Context(), owner.Pool.Config().ConnString(), func(config *pgxpool.Config) { config.ConnConfig.Tracer = trace })
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)

	err = c.mutateJobVectors(ctx, *job, true, func(context.Context) error { return errors.New("a request was sent") })
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "a request was sent")
	requireMutationState(t.Context(), t, owner, id, false, false)
	require.NoError(t, owner.CheckPublication(t.Context(), *job))
}

func TestDeletionWithoutTheAnswerToItsClaim(t *testing.T) {
	parallelDatabaseTest(t)
	owner := activatedDatabase(t)
	prepare := func(t *testing.T, c *Client) pgtest.LostClaim {
		doc := acceptDocument(t, owner, t.Name(), false, false)
		remove := func(c *Client) func(context.Context) error {
			return func(ctx context.Context) error {
				return c.DeleteWithCleanup(ctx, doc.id, newDeletionRecorder().ops(doc.incarnation))
			}
		}
		return pgtest.LostClaim{
			Run:    remove(c),
			Again:  remove(owner),
			Table:  "document_deletions",
			Key:    "document_id",
			Row:    string(doc.id),
			Column: "claim",
		}
	}
	requireLostClaimCleared(t, owner, func(sql string) bool { return strings.Contains(sql, "UPDATE document_deletions r SET claim=") }, prepare)
	requireClaimClearedAfterCommit(t, owner, prepare)
}

func TestHeldReleaseWithoutTheAnswerToItsClaim(t *testing.T) {
	parallelDatabaseTest(t)
	owner := jobsDatabase(t)
	type release func(context.Context, *Client, domain.DocumentID, string, domain.DeleteOperations) error
	for name, run := range map[string]release{
		"on a session of its own": guardedHeldRelease,
		"on the pool": func(ctx context.Context, c *Client, id domain.DocumentID, incarnation string, ops domain.DeleteOperations) error {
			return c.ReleaseHeldDeletion(ctx, id, incarnation, ops)
		},
	} {
		t.Run(name, func(t *testing.T) {
			prepare := func(t *testing.T, c *Client) pgtest.LostClaim {
				id, incarnation, _ := pendingHeldSource(t, owner)
				var keys []string
				ops := heldSourceOps(t, &keys)
				return pgtest.LostClaim{
					Run:    func(ctx context.Context) error { return run(ctx, c, id, incarnation, ops) },
					Again:  func(ctx context.Context) error { return run(ctx, owner, id, incarnation, ops) },
					Table:  "document_deletions",
					Key:    "document_id",
					Row:    string(id),
					Column: "claim",
				}
			}
			requireLostClaimCleared(t, owner, isCommit, prepare)
			requireClaimClearedAfterCommit(t, owner, prepare)
		})
	}
}

func TestVectorCleanupWithoutTheAnswerToItsClaim(t *testing.T) {
	parallelDatabaseTest(t)
	owner := manifestDatabase(t)
	match := func(sql string) bool { return strings.Contains(sql, "UPDATE hosted_vector_cleanups c") }
	requireLostClaimCleared(t, owner, match, func(t *testing.T, c *Client) pgtest.LostClaim {
		id := acceptManifested(t, owner, t.Name())
		attempt := startManifestAttempt(t, owner, id, "worker")
		completed, err := owner.CompleteJob(t.Context(), attempt.job, attempt.chunks(id, t.Name()), domain.IndexObservation{})
		require.NoError(t, err)
		require.True(t, completed)
		require.NoError(t, owner.DeleteDocument(t.Context(), id))
		claim := func(c *Client) func(context.Context) error {
			return func(ctx context.Context) error {
				task, claimErr := c.ClaimVectorCleanup(ctx, "sweeper", time.Minute, 0)
				if claimErr == nil && (task == nil || task.RevisionID != attempt.revision) {
					return errors.New("the revision was not claimed")
				}
				return claimErr
			}
		}
		return pgtest.LostClaim{
			Run:    claim(c),
			Again:  claim(owner),
			Table:  "hosted_vector_cleanups",
			Key:    "revision_id",
			Row:    attempt.revision,
			Column: "lease_token",
		}
	})
}
