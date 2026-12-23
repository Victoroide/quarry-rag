package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestAdmissionRecordsBackendFormatAndPreservesItOnRetry(t *testing.T) {
	c := jobsDatabase(t)
	ctx := t.Context()
	req := jobsRequest("same body")
	req.CallerSupplied = true
	req.SupportsScopedVectors = true
	first, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, first.Outcome)
	job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.False(t, job.ScopedVectors)
	require.NotEmpty(t, job.Incarnation)

	require.NoError(t, c.FailJob(ctx, *job, "test retry"))
	_, err = c.Pool.Exec(ctx, `UPDATE document_deletion_activation SET activated_at=clock_timestamp()`)
	require.NoError(t, err)
	requeued, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptRequeued, requeued.Outcome)
	retry, err := c.ClaimJob(ctx, job.LeaseOwner, time.Minute, 5)
	require.NoError(t, err)
	require.False(t, retry.ScopedVectors)
	require.Equal(t, job.Incarnation, retry.Incarnation)
	require.Equal(t, job.Attempts, retry.Attempts)
	requireStaleJobRejected(t, c, *job)

	require.NoError(t, c.DeleteDocument(ctx, first.DocumentID))
	_, err = c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	replacement, err := c.ClaimJob(ctx, job.LeaseOwner, time.Minute, 5)
	require.NoError(t, err)
	require.True(t, replacement.ScopedVectors)
	require.NotEqual(t, job.Incarnation, replacement.Incarnation)
	requireStaleJobRejected(t, c, *retry)

	ordinary := jobsRequest("ordinary production admission")
	_, err = c.AcceptDocument(ctx, ordinary)
	require.NoError(t, err)
	legacy, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.False(t, legacy.ScopedVectors)
}

func requireStaleJobRejected(t *testing.T, c *Client, stale domain.Job) {
	t.Helper()
	ctx := t.Context()
	owned, err := c.HeartbeatJob(ctx, stale, time.Minute)
	require.NoError(t, err)
	require.False(t, owned)
	require.ErrorIs(t, c.StoreOCRText(ctx, stale, "stale OCR"), domain.ErrJobNotOwned)
	require.ErrorIs(t, c.RetryJob(ctx, stale, 0, "stale retry"), domain.ErrJobNotOwned)
	require.ErrorIs(t, c.FailJob(ctx, stale, "stale failure"), domain.ErrJobNotOwned)
	require.ErrorIs(t, c.ReleaseJob(ctx, stale), domain.ErrJobNotOwned)
	complete, err := c.CompleteJob(ctx, stale, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.False(t, complete)
	require.ErrorIs(t, c.mutateJobVectors(ctx, stale, false, func(context.Context) error {
		t.Error("stale job reached the vector store")
		return nil
	}), domain.ErrJobNotOwned)
}

func TestExpiredLeaseRejectsEveryMutationAndTransition(t *testing.T) {
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "expired lease")
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE document_id=$1`, id)
	require.NoError(t, err)
	requireStaleJobRejected(t, c, *job)
}

func TestVectorMutationClaimUsesDatabaseClockAndReleasesConnection(t *testing.T) {
	observer := jobsDatabase(t)
	ctx := t.Context()
	_, err := observer.Pool.Exec(ctx, `CREATE SCHEMA test_clock;
		CREATE FUNCTION test_clock.clock_timestamp() RETURNS timestamptz LANGUAGE SQL VOLATILE AS
		'SELECT pg_catalog.clock_timestamp() + current_setting(''quarry.clock_offset'')::interval'`)
	require.NoError(t, err)
	for _, shift := range []int{-90, 90} {
		t.Run(fmt.Sprint(shift), func(t *testing.T) {
			c, err := NewClient(t.Context(), observer.Pool.Config().ConnString(), func(cfg *pgxpool.Config) {
				cfg.MaxConns = 1
				cfg.ConnConfig.RuntimeParams["search_path"] = "test_clock,pg_catalog,public"
				cfg.ConnConfig.RuntimeParams["quarry.clock_offset"] = fmt.Sprintf("%d seconds", shift)
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
			id := jobsAccept(t, c, fmt.Sprintf("clock shifted %d seconds", shift))
			// Column defaults use their original built-in clock. Move this queued
			// job onto the shifted clock before claiming it.
			_, err = c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET next_attempt_at=clock_timestamp() WHERE document_id=$1`, id)
			require.NoError(t, err)
			const lease = 1200 * time.Millisecond
			job, err := c.ClaimJob(t.Context(), "worker", lease, 5)
			require.NoError(t, err)
			require.NotNil(t, job)
			callCtx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			started, finish := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(finish) })
			defer unblock()
			result := make(chan error, 1)
			go func() {
				result <- c.mutateJobVectors(callCtx, *job, false, func(ctx context.Context) error {
					close(started)
					select {
					case <-finish:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			select {
			case <-started:
			case mutationErr := <-result:
				t.Fatalf("mutation did not start: %v", mutationErr)
			case <-callCtx.Done():
				t.Fatal(callCtx.Err())
			}
			var remaining float64
			require.NoError(t, observer.Pool.QueryRow(callCtx, `SELECT extract(epoch FROM
				vector_mutation_until-pg_catalog.clock_timestamp()) FROM documents WHERE id=$1`, id).Scan(&remaining))
			require.InDelta(t, float64(8+shift), remaining, 1.5)
			for range 3 {
				renewCtx, stop := context.WithTimeout(callCtx, lease/2)
				owned, renewErr := c.HeartbeatJob(renewCtx, *job, lease)
				stop()
				require.NoError(t, renewErr)
				require.True(t, owned)
				<-time.After(lease / 2)
			}
			unblock()
			require.NoError(t, <-result)
			requireMutationState(callCtx, t, observer, id, false, false)
			ok, err := c.CompleteJob(t.Context(), *job, nil, domain.IndexObservation{})
			require.NoError(t, err)
			require.True(t, ok)
		})
	}
}

func TestVectorMutationDistinguishesConfirmationInterruptionAndUnknownReply(t *testing.T) {
	c := jobsDatabase(t)
	for _, scenario := range []string{"confirmed", "interrupted", "unknown reply", "expired acknowledgment"} {
		t.Run(scenario, func(t *testing.T) {
			id := jobsAccept(t, c, scenario)
			ctx := t.Context()
			job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
			require.NoError(t, err)
			confirmed := func(context.Context) error { return nil }
			switch scenario {
			case "confirmed":
				require.NoError(t, c.mutateJobVectors(ctx, *job, false, confirmed))
				requireMutationState(ctx, t, c, id, false, false)
			case "interrupted":
				require.Panics(t, func() {
					_ = c.mutateJobVectors(ctx, *job, false, func(context.Context) error { panic("interrupted before checkpoint") })
				})
				requireMutationState(ctx, t, c, id, true, false)
				require.ErrorIs(t, c.mutateJobVectors(ctx, *job, false, confirmed), domain.ErrJobNotOwned)
				_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp() WHERE id=$1`, id)
				require.NoError(t, err)
			case "unknown reply":
				err = c.mutateJobVectors(ctx, *job, false, func(context.Context) error { return context.DeadlineExceeded })
				require.ErrorIs(t, err, context.DeadlineExceeded)
				requireMutationState(ctx, t, c, id, false, true)
			case "expired acknowledgment":
				err = c.mutateJobVectors(ctx, *job, false, func(ctx context.Context) error {
					_, updateErr := c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp() WHERE id=$1`, id)
					return updateErr
				})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, domain.ErrJobNotOwned)
				requireMutationState(ctx, t, c, id, false, true)
			}
			require.NoError(t, c.mutateJobVectors(ctx, *job, false, confirmed))
			requireMutationState(ctx, t, c, id, false, scenario != "confirmed")
			require.NoError(t, c.FailJob(ctx, *job, "fixture complete"))
		})
	}
}

func TestExpiredMutationAtAttemptExhaustion(t *testing.T) {
	c := jobsDatabase(t)
	for _, mutation := range []struct {
		name    string
		deletes bool
	}{{name: "upsert"}, {name: "delete", deletes: true}} {
		t.Run(mutation.name, func(t *testing.T) {
			ctx := t.Context()
			id := jobsAccept(t, c, "interrupted "+mutation.name)
			job, err := c.ClaimJob(ctx, "worker", time.Minute, 1)
			require.NoError(t, err)
			require.NotNil(t, job)
			require.False(t, job.ScopedVectors)
			require.Panics(t, func() {
				_ = c.mutateJobVectors(ctx, *job, mutation.deletes, func(context.Context) error {
					panic("worker interrupted before checkpoint")
				})
			})
			requireMutationState(ctx, t, c, id, true, false)
			_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
			require.NoError(t, err)
			_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp()-interval '5 minutes' WHERE document_id=$1`, id)
			require.NoError(t, err)

			next, err := c.ClaimJob(ctx, "replacement worker", time.Minute, 1)
			require.NoError(t, err)
			require.Nil(t, next)
			requireFailedJobRemoved(ctx, t, c, id)
			requireSettledMutation(ctx, t, c, id, mutation.deletes)
			doc, err := c.GetDocument(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, doc)
			require.NoError(t, c.CheckLiveVectorRemoval(ctx, doc))
			require.NoError(t, c.RemoveLiveDocument(ctx, doc))
		})
	}
}

func TestLegacyRemovalRetriesAfterFailedJobMutationExpires(t *testing.T) {
	c := jobsDatabase(t)
	ctx := t.Context()
	id := jobsAccept(t, c, "terminal failure with an in-flight delete")
	job, err := c.ClaimJob(ctx, "worker", time.Minute, 1)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.False(t, job.ScopedVectors)
	doc, err := c.GetDocument(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, doc)

	err = c.mutateJobVectors(ctx, *job, true, func(ctx context.Context) error {
		require.NoError(t, c.FailJob(ctx, *job, "terminal failure"))
		requireFailedJobRemoved(ctx, t, c, id)
		requireMutationState(ctx, t, c, id, true, false)
		require.ErrorIs(t, c.CheckLiveVectorRemoval(ctx, doc), domain.ErrLiveVectorMutation)
		require.ErrorIs(t, c.RemoveLiveDocument(ctx, doc), domain.ErrLiveVectorMutation)

		_, expireErr := c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
		require.NoError(t, expireErr)
		require.NoError(t, c.CheckLiveVectorRemoval(ctx, doc))
		requireSettledMutation(ctx, t, c, id, true)
		return nil
	})
	require.ErrorIs(t, err, domain.ErrJobNotOwned, "the late checkpoint used the retired claim token")
	requireSettledMutation(ctx, t, c, id, true)
	require.NoError(t, c.RemoveLiveDocument(ctx, doc))
	exists, err := c.DocumentExists(ctx, id)
	require.NoError(t, err)
	require.False(t, exists)
}

func requireFailedJobRemoved(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) {
	t.Helper()
	var status string
	var jobs int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT status,
		(SELECT count(*) FROM ingest_jobs WHERE document_id=d.id) FROM documents d WHERE id=$1`, id).Scan(&status, &jobs))
	require.Equal(t, "failed", status)
	require.Zero(t, jobs)
}

func requireSettledMutation(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID, deletes bool) {
	t.Helper()
	requireMutationState(ctx, t, c, id, false, true)
	var deleteUncertain, pendingDelete bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT vector_delete_uncertain,vector_mutation_deletes
		FROM documents WHERE id=$1`, id).Scan(&deleteUncertain, &pendingDelete))
	require.Equal(t, deletes, deleteUncertain)
	require.False(t, pendingDelete)
}

func requireMutationState(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID, pending, uncertain bool) {
	t.Helper()
	var gotPending, gotUncertain, hasClaim, hasExpiry bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT vector_mutation_pending,vector_mutation_uncertain,
		vector_mutation_claim IS NOT NULL,vector_mutation_until IS NOT NULL FROM documents WHERE id=$1`, id).
		Scan(&gotPending, &gotUncertain, &hasClaim, &hasExpiry))
	require.Equal(t, pending, gotPending)
	require.Equal(t, uncertain, gotUncertain)
	require.Equal(t, pending, hasClaim)
	require.Equal(t, pending, hasExpiry)
}

func TestUnresolvedUntaggedDeleteBlocksPublication(t *testing.T) {
	c := jobsDatabase(t)
	ctx := t.Context()
	id := jobsAccept(t, c, "shared untagged physical target")
	first, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, first)
	err = c.MutateJobVectors(ctx, *first, func(ctx context.Context) error {
		return domain.DispatchVectorMutation(ctx, true, func(context.Context) error {
			return context.DeadlineExceeded
		})
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, c.RetryJob(ctx, *first, 0, "provider reply lost"))
	second, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.NoError(t, c.mutateJobVectors(ctx, *second, false, func(context.Context) error { return nil }))
	completed, err := c.CompleteJob(ctx, *second, nil, domain.IndexObservation{})
	require.ErrorContains(t, err, "mutation is unresolved")
	require.False(t, completed)
	var status string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT status FROM documents WHERE id=$1`, id).Scan(&status))
	require.Equal(t, "processing", status)
}

// awaitClaimEnd waits until the claim of the running vector request has ended in PostgreSQL.
func awaitClaimEnd(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) {
	t.Helper()
	require.Eventually(t, func() bool {
		var ended bool
		err := c.Pool.QueryRow(ctx, `SELECT vector_mutation_until<=clock_timestamp() FROM documents WHERE id=$1`, id).Scan(&ended)
		return err == nil && ended
	}, 5*time.Second, 5*time.Millisecond)
}

// The claim of a request ends together with the time limit of the request. That says nothing about the job.
func TestTimedOutVectorRequestLeavesTheJobToItsWorker(t *testing.T) {
	c := jobsDatabase(t)
	for _, deletes := range []bool{false, true} {
		t.Run(fmt.Sprintf("deletes %t", deletes), func(t *testing.T) {
			ctx := t.Context()
			id := jobsAccept(t, c, fmt.Sprintf("no answer, deletes %t", deletes))
			job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
			require.NoError(t, err)
			callCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			err = c.mutateJobVectors(callCtx, *job, deletes, func(callCtx context.Context) error {
				<-callCtx.Done()
				awaitClaimEnd(ctx, t, c, id)
				return callCtx.Err()
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, domain.ErrJobNotOwned)
			requireSettledMutation(ctx, t, c, id, deletes)

			require.NoError(t, c.RetryJob(ctx, *job, -manifestHeadStart, err.Error()))
			var reason string
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT last_error FROM documents WHERE id=$1`, id).Scan(&reason))
			require.Equal(t, context.DeadlineExceeded.Error(), reason)
			next, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
			require.NoError(t, err)
			require.NotNil(t, next, "the next attempt does not wait for the lease")
			require.Equal(t, 2, next.Attempts)
			requireStaleJobRejected(t, c, *job)
			require.NoError(t, c.FailJob(ctx, *next, "fixture complete"))
		})
	}
}

func TestTimedOutVectorRequestOfALostJobChangesNothing(t *testing.T) {
	c := jobsDatabase(t)
	for _, replacementWrites := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement writes %t", replacementWrites), func(t *testing.T) {
			ctx := t.Context()
			id := jobsAccept(t, c, fmt.Sprintf("lost job, replacement writes %t", replacementWrites))
			job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
			require.NoError(t, err)
			var next *domain.Job
			callCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			err = c.mutateJobVectors(callCtx, *job, false, func(callCtx context.Context) error {
				_, expireErr := c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp()-interval '5 minutes' WHERE document_id=$1`, id)
				require.NoError(t, expireErr)
				<-callCtx.Done()
				awaitClaimEnd(ctx, t, c, id)
				var claimErr error
				next, claimErr = c.ClaimJob(ctx, "replacement", time.Minute, 5)
				require.NoError(t, claimErr)
				require.NotNil(t, next)
				if replacementWrites {
					require.NoError(t, c.mutateJobVectors(ctx, *next, false, func(context.Context) error { return nil }))
				}
				return callCtx.Err()
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			if replacementWrites {
				require.ErrorIs(t, err, domain.ErrJobNotOwned, "another request already settled the claim")
			}
			requireMutationState(ctx, t, c, id, false, true)

			requireStaleJobRejected(t, c, *job)
			var reason *string
			var attempts int
			var owner string
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT d.last_error,j.attempts,j.lease_owner FROM documents d
				JOIN ingest_jobs j ON j.document_id=d.id WHERE d.id=$1`, id).Scan(&reason, &attempts, &owner))
			require.Nil(t, reason)
			require.Equal(t, 2, attempts)
			require.Equal(t, "replacement", owner)
			require.NoError(t, c.FailJob(ctx, *next, "fixture complete"))
		})
	}
}

// confirmLate runs a request that the index confirms in time. PostgreSQL gets the outcome only after the
// claim of the request has ended and between has returned.
func confirmLate(ctx context.Context, t *testing.T, c *Client, job domain.Job, deletes bool, between func()) error {
	t.Helper()
	writer, err := NewClient(ctx, c.Pool.Config().ConnString(), func(cfg *pgxpool.Config) { cfg.MaxConns = 1 })
	require.NoError(t, err)
	defer func() { require.NoError(t, writer.Close(context.WithoutCancel(ctx))) }()
	callCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	confirmed, result := make(chan *pgxpool.Conn, 1), make(chan error, 1)
	go func() {
		result <- writer.mutateJobVectors(callCtx, job, deletes, func(callCtx context.Context) error {
			// Without its only connection the writer cannot store the outcome.
			conn, acquireErr := writer.Pool.Acquire(callCtx)
			if acquireErr == nil {
				confirmed <- conn
			}
			return acquireErr
		})
	}()
	select {
	case conn := <-confirmed:
		defer conn.Release()
		awaitClaimEnd(ctx, t, c, job.Document.ID)
		between()
		conn.Release()
		return <-result
	case err = <-result:
		t.Fatalf("the request was not confirmed: %v", err)
		return err
	}
}

// An outcome that is stored too late does not count, but it says nothing about the job.
func TestLateConfirmationLeavesTheJobToItsWorker(t *testing.T) {
	c := activatedDatabase(t)
	for _, tagged := range []bool{false, true} {
		for _, deletes := range []bool{false, true} {
			t.Run(fmt.Sprintf("tagged %t, deletes %t", tagged, deletes), func(t *testing.T) {
				ctx := t.Context()
				id := acceptDocument(t, c, t.Name(), tagged, false).id
				job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
				require.NoError(t, err)
				err = confirmLate(ctx, t, c, *job, deletes, func() {})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, domain.ErrJobNotOwned)
				requireSettledMutation(ctx, t, c, id, deletes)

				require.NoError(t, c.RetryJob(ctx, *job, -manifestHeadStart, err.Error()))
				next, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
				require.NoError(t, err)
				require.NotNil(t, next, "the next attempt does not wait for the lease")
				require.Equal(t, 2, next.Attempts)
				requireStaleJobRejected(t, c, *job)
				published, err := c.CompleteJob(ctx, *next, nil, domain.IndexObservation{})
				require.Equal(t, tagged, published)
				if !tagged {
					require.ErrorContains(t, err, "vector mutation is unresolved")
					require.NoError(t, c.FailJob(ctx, *next, "fixture complete"))
				}
			})
		}
	}
}

// After the claim of a request has ended, others may send requests for the same document. Some of them
// leave the claim in the row, so an unchanged claim does not show that no other request started.
func TestLateConfirmationDoesNotCountBecauseAnotherRequestCanStart(t *testing.T) {
	type attempt struct {
		c   *Client
		doc liveDocument
		// finish ends the other request after the late outcome was stored.
		finish func(ctx context.Context, t *testing.T)
	}
	replacement := func(ctx context.Context, t *testing.T, a *attempt) *domain.Job {
		expireJobLeaseContext(ctx, t, a.c, a.doc.id)
		next, err := a.c.ClaimJob(ctx, "replacement", time.Minute, 5)
		require.NoError(t, err)
		require.NotNil(t, next)
		a.finish = func(ctx context.Context, t *testing.T) {
			require.NoError(t, a.c.FailJob(ctx, *next, "fixture complete"))
		}
		return next
	}
	for _, tc := range []struct {
		name string
		// inactive runs before the activation of deletion receipts.
		inactive bool
		formats  []bool
		// start returns when the other request may be sent.
		start func(ctx context.Context, t *testing.T, a *attempt)
		// kept reports whether the row still has the claim of the first request.
		kept bool
	}{
		{name: "next worker with a claim", formats: []bool{false, true}, start: func(ctx context.Context, t *testing.T, a *attempt) {
			next := replacement(ctx, t, a)
			require.NoError(t, a.c.mutateJobVectors(ctx, *next, false, func(context.Context) error { return nil }))
		}},
		// With HOSTED_VECTOR_MANIFEST=true a worker writes without a claim.
		{name: "next worker with a manifest", formats: []bool{false, true}, kept: true, start: func(ctx context.Context, t *testing.T, a *attempt) {
			persistManifestAttemptWithChunk(ctx, t, a.c, a.doc.id, *replacement(ctx, t, a), uuid.NewString())
		}},
		{name: "deletion with a receipt", formats: []bool{false, true}, kept: true, start: func(ctx context.Context, t *testing.T, a *attempt) {
			recorder := newDeletionRecorder()
			entered, release, removed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			block := func(context.Context) error { close(entered); <-release; return nil }
			recorder.hook("vectors", block)
			recorder.hook("revision", block)
			go func() { removed <- a.c.DeleteWithCleanup(ctx, a.doc.id, recorder.ops(a.doc.incarnation)) }()
			select {
			case <-entered:
			case err := <-removed:
				t.Fatalf("the deletion sent no request: %v", err)
			}
			a.finish = func(ctx context.Context, t *testing.T) {
				close(release)
				require.NoError(t, <-removed)
				var held bool
				require.NoError(t, a.c.Pool.QueryRow(ctx, `SELECT held FROM document_deletions WHERE document_id=$1`, a.doc.id).Scan(&held))
				require.True(t, held, "the unknown outcome keeps the ID reserved")
			}
		}},
		{name: "deletion without a receipt", inactive: true, formats: []bool{true}, start: func(ctx context.Context, t *testing.T, a *attempt) {
			require.NoError(t, legacySession(ctx, t, a.c, a.doc.id, func(store *legacyDeletion) {
				_, err := store.PrepareLegacyDeletion(ctx, a.doc.id, hostedSpec)
				require.NoError(t, err)
			}))
		}},
		// Without tags such a deletion waits for the job, so this one sends no request.
		{name: "refused deletion without a receipt", inactive: true, formats: []bool{false}, kept: true, start: func(ctx context.Context, t *testing.T, a *attempt) {
			require.NoError(t, legacySession(ctx, t, a.c, a.doc.id, func(store *legacyDeletion) {
				_, err := store.PrepareLegacyDeletion(ctx, a.doc.id, hostedSpec)
				require.ErrorIs(t, err, domain.ErrLiveVectorMutation)
			}))
		}},
	} {
		for _, tagged := range tc.formats {
			t.Run(fmt.Sprintf("%s, tagged %t", tc.name, tagged), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				a := &attempt{c: jobsDatabase(t)}
				if tc.inactive {
					a.doc = acceptDocument(t, a.c, tc.name, false, false)
					if tagged {
						markTagged(ctx, t, a.c, a.doc.id)
					}
				} else {
					_, err := a.c.ActivateDeletion(ctx)
					require.NoError(t, err)
					a.doc = acceptDocument(t, a.c, tc.name, tagged, false)
				}
				job, err := a.c.ClaimJob(ctx, "worker", time.Minute, 5)
				require.NoError(t, err)
				require.Equal(t, tagged, job.ScopedVectors)
				err = confirmLate(ctx, t, a.c, *job, false, func() {
					tc.start(ctx, t, a)
					var kept bool
					require.NoError(t, a.c.Pool.QueryRow(ctx, `SELECT vector_mutation_claim IS NOT NULL FROM documents WHERE id=$1`, a.doc.id).Scan(&kept))
					require.Equal(t, tc.kept, kept)
				})
				if tc.kept {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.ErrorIs(t, err, domain.ErrJobNotOwned)
				}
				requireMutationState(ctx, t, a.c, a.doc.id, false, true)
				if a.finish != nil {
					requireStaleJobRejected(t, a.c, *job)
					a.finish(ctx, t)
				}
			})
		}
	}
}

// The check before the paid work and the completion after it have to agree. A refusal is final: the completion
// refuses the document too, also after a confirmed request of the same attempt.
func TestPublicationCheckAgreesWithCompletion(t *testing.T) {
	c := activatedDatabase(t)
	c.EnableHostedVectorManifests(true)
	const none, write, erase = "none", "write", "delete"
	for _, tagged := range []bool{false, true} {
		for _, manifest := range []bool{false, true} {
			for _, unknown := range []string{none, write, erase} {
				for _, stays := range []bool{false, true} {
					if unknown == none && stays {
						continue
					}
					t.Run(fmt.Sprintf("tagged %t, manifest %t, unknown %s, claim stays %t", tagged, manifest, unknown, stays), func(t *testing.T) {
						ctx := t.Context()
						id := acceptDocument(t, c, t.Name(), tagged, false).id
						first, err := c.ClaimJob(ctx, "first", time.Minute, 5)
						require.NoError(t, err)
						if unknown != none {
							_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending=$2,vector_mutation_deletes=$2 AND $3,
								vector_mutation_claim=CASE WHEN $2 THEN gen_random_uuid() END,
								vector_mutation_until=CASE WHEN $2 THEN clock_timestamp()-interval '1 second' END,
								vector_mutation_uncertain=NOT $2,vector_delete_uncertain=NOT $2 AND $3 WHERE id=$1`, id, stays, unknown == erase)
							require.NoError(t, err)
						}
						require.NoError(t, c.RetryJob(ctx, *first, 0, "no answer"))
						job, err := c.ClaimJob(ctx, "next", time.Minute, 5)
						require.NoError(t, err)
						require.NotNil(t, job)
						attempt := manifestAttempt{job: *job, chunkID: uuid.NewString()}
						if manifest {
							attempt = persistManifestAttempt(t, c, id, *job)
						}

						before := publicationState(t, c, id)
						refusal := c.CheckPublication(ctx, attempt.job)
						require.Equal(t, before, publicationState(t, c, id), "the check changes nothing")
						if !manifest {
							legacyMutation(t, c, *job, false, nil)
						}
						published, err := c.CompleteJob(ctx, attempt.job, attempt.chunks(id, "text"), domain.IndexObservation{})
						if !tagged && (unknown == erase || unknown == write && !manifest) {
							require.ErrorIs(t, refusal, domain.ErrPermanent)
							require.ErrorIs(t, refusal, domain.ErrVectorTargetUnresolved)
							require.ErrorIs(t, err, domain.ErrVectorTargetUnresolved)
							require.False(t, published)
							require.NoError(t, c.FailJob(ctx, *job, refusal.Error()))
							return
						}
						require.NoError(t, refusal)
						require.NoError(t, err)
						require.True(t, published)
					})
				}
			}
		}
	}
}

// After a write without a known result, only a worker with manifests can publish an untagged document. So it gets the
// job first, and a worker without manifests ends the job when none came.
func TestWorkersWithManifestsClaimFirstAfterAnUnknownWrite(t *testing.T) {
	c := activatedDatabase(t)
	for _, tc := range []struct {
		name            string
		tagged          bool
		pending, erases bool
		unknown, waits  bool
	}{
		{name: "nothing unknown"},
		{name: "unknown write", unknown: true, waits: true},
		{name: "abandoned write", pending: true, waits: true},
		{name: "unknown delete", unknown: true, erases: true},
		{name: "abandoned delete", pending: true, erases: true},
		{name: "unknown write of a tagged document", tagged: true, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id := acceptDocument(t, c, t.Name(), tc.tagged, false).id
			_, err := c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending=$2,vector_mutation_deletes=$2 AND $3,
				vector_mutation_until=CASE WHEN $2 THEN clock_timestamp()-interval '1 second' END,
				vector_mutation_claim=CASE WHEN $2 THEN gen_random_uuid() END,
				vector_mutation_uncertain=$4,vector_delete_uncertain=$4 AND $3 WHERE id=$1`, id, tc.pending, tc.erases, tc.unknown)
			require.NoError(t, err)
			claim := func(manifests bool) *domain.Job {
				c.EnableHostedVectorManifests(manifests)
				job, claimErr := c.ClaimJob(ctx, "worker", time.Minute, 5)
				require.NoError(t, claimErr)
				return job
			}
			job := claim(false)
			require.Equal(t, tc.waits, job == nil)
			if tc.waits {
				job = claim(true)
				require.NotNil(t, job, "a worker with manifests does not wait")
				require.NoError(t, c.CheckPublication(ctx, domain.Job{Document: job.Document, Incarnation: job.Incarnation, RevisionID: uuid.NewString()}))
				// Its lease ends without a result, and it does not come back.
				_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp()-make_interval(secs=>$2) WHERE document_id=$1`, id, manifestHeadStart.Seconds()-30)
				require.NoError(t, err)
				require.Nil(t, claim(false))
				_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp()-make_interval(secs=>$2) WHERE document_id=$1`, id, manifestHeadStart.Seconds())
				require.NoError(t, err)
				job = claim(false)
				require.NotNil(t, job)
				require.ErrorIs(t, c.CheckPublication(ctx, *job), domain.ErrPermanent)
			}
			require.NoError(t, c.FailJob(ctx, *job, "done"))
		})
	}
}

func TestPublicationCheckOrders(t *testing.T) {
	c := jobsDatabase(t)
	start := func(t *testing.T) domain.Job {
		t.Helper()
		id := jobsAccept(t, c, t.Name())
		job, err := c.ClaimJob(t.Context(), "first", time.Minute, 5)
		require.NoError(t, err)
		require.Equal(t, id, job.Document.ID)
		t.Cleanup(func() {
			require.NoError(t, c.DeleteDocument(context.WithoutCancel(t.Context()), id))
		})
		return *job
	}

	t.Run("open request", func(t *testing.T) {
		job := start(t)
		require.NoError(t, c.mutateJobVectors(t.Context(), job, true, func(ctx context.Context) error {
			return c.CheckPublication(ctx, job)
		}), "a request with an open claim has no unknown result yet")
	})

	t.Run("lease lost during a request", func(t *testing.T) {
		ctx := t.Context()
		job := start(t)
		var next *domain.Job
		err := confirmLate(ctx, t, c, job, true, func() {
			expireJobLeaseContext(ctx, t, c, job.Document.ID)
			var claimErr error
			next, claimErr = c.ClaimJob(ctx, "next", time.Minute, 5)
			require.NoError(t, claimErr)
			require.ErrorIs(t, c.CheckPublication(ctx, *next), domain.ErrPermanent, "the claim has ended, its outcome is not stored yet")
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, c.CheckPublication(ctx, *next), domain.ErrPermanent, "the late confirmation does not count")
		requireStaleJobRejected(t, c, job)
		require.NoError(t, c.FailJob(ctx, *next, "unresolved"))
	})

	t.Run("outcome is being stored", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		job := start(t)
		_, err := c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending=TRUE,vector_mutation_claim=gen_random_uuid(),
			vector_mutation_until=clock_timestamp()-interval '1 second' WHERE id=$1`, job.Document.ID)
		require.NoError(t, err)
		tx, err := c.Pool.Begin(ctx)
		require.NoError(t, err)
		defer rollbackIngestTx(ctx, tx)
		// The confirmation was in time, but its transaction is still open when the claim ends.
		_, err = tx.Exec(ctx, `UPDATE documents SET vector_mutation_pending=FALSE,vector_mutation_claim=NULL,vector_mutation_until=NULL WHERE id=$1`, job.Document.ID)
		require.NoError(t, err)
		checked := make(chan error, 1)
		go func() { checked <- c.CheckPublication(ctx, job) }()
		require.Eventually(t, func() bool {
			var waiting bool
			scanErr := c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
				AND wait_event_type='Lock' AND query LIKE '%FOR SHARE) d')`).Scan(&waiting)
			return scanErr == nil && (waiting || len(checked) == 1)
		}, 5*time.Second, 5*time.Millisecond)
		require.NoError(t, tx.Commit(ctx))
		require.NoError(t, <-checked)
	})

	t.Run("replaced document", func(t *testing.T) {
		ctx := t.Context()
		job := start(t)
		require.ErrorIs(t, c.mutateJobVectors(ctx, job, true, func(context.Context) error { return context.DeadlineExceeded }), context.DeadlineExceeded)
		require.ErrorIs(t, c.CheckPublication(ctx, job), domain.ErrPermanent)
		require.NoError(t, c.DeleteDocument(ctx, job.Document.ID))
		require.NoError(t, c.CheckPublication(ctx, job), "a deleted document has no answer")
		result, err := c.AcceptDocument(ctx, shapedRequest(job.Document.ID, "replacement"))
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, result.Outcome)
		next, err := c.ClaimJob(ctx, "next", time.Minute, 5)
		require.NoError(t, err)
		require.ErrorIs(t, c.mutateJobVectors(ctx, *next, true, func(context.Context) error { return context.DeadlineExceeded }), context.DeadlineExceeded)
		require.NoError(t, c.CheckPublication(ctx, job), "the record of the replacement says nothing about the old job")
		requireStaleJobRejected(t, c, job)
	})
}

// A worker without manifests lost a tagged document during a request. The next one publishes a manifest, and then
// the first gets its answer.
func TestLateOutcomeOfATaggedAttemptAfterManifestPublication(t *testing.T) {
	c := activatedDatabase(t)
	c.EnableHostedVectorManifests(true)
	for _, deletes := range []bool{false, true} {
		t.Run(fmt.Sprintf("deletes %t", deletes), func(t *testing.T) {
			ctx := t.Context()
			id := acceptDocument(t, c, t.Name(), true, false).id
			job, err := c.ClaimJob(ctx, "first", time.Minute, 5)
			require.NoError(t, err)
			var state string
			err = confirmLate(ctx, t, c, *job, deletes, func() {
				expireJobLeaseContext(ctx, t, c, id)
				claimed, claimErr := c.ClaimJob(ctx, "next", time.Minute, 5)
				require.NoError(t, claimErr)
				require.NotNil(t, claimed)
				next := persistManifestAttemptWithChunk(ctx, t, c, id, *claimed, uuid.NewString())
				published, completeErr := c.CompleteJob(ctx, next.job, next.chunks(id, "text"), domain.IndexObservation{})
				require.NoError(t, completeErr)
				require.True(t, published)
				requireSettledMutation(ctx, t, c, id, deletes)
				state = publicationStateContext(ctx, t, c, id)
			})
			require.ErrorIs(t, err, domain.ErrJobNotOwned)
			require.Equal(t, state, publicationState(t, c, id), "the late outcome changes nothing")
		})
	}
}
