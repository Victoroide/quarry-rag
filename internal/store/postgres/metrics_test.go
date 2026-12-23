package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestPendingIngestJobsUsesPersistedState(t *testing.T) {
	c := jobsDatabase(t)
	queue, err := c.IngestJobQueue(t.Context())
	require.NoError(t, err)
	require.Zero(t, queue.Pending)
	jobsAccept(t, c, "pending document")
	jobsAccept(t, c, "another pending document")
	queue, err = c.IngestJobQueue(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, queue.Pending)
	job, err := c.ClaimJob(t.Context(), "metrics", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	queue, err = c.IngestJobQueue(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, queue.Pending)
	require.NoError(t, c.RetryJob(t.Context(), *job, time.Minute, "temporary"))
	queue, err = c.IngestJobQueue(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, queue.Pending)
}

func TestIngestJobQueueShowsRunningAndOldJobs(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	read := func() metrics.JobQueue {
		t.Helper()
		queue, err := c.IngestJobQueue(t.Context())
		require.NoError(t, err)
		return queue
	}
	require.Equal(t, metrics.JobQueue{Known: true}, read())

	old := jobsAccept(t, c, "old document")
	jobsAccept(t, c, "new document")
	require.Less(t, read().OldestAge, time.Hour)
	_, err := c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET created_at=NOW()-interval '2 hours' WHERE document_id=$1`, string(old))
	require.NoError(t, err)
	queue := read()
	require.Equal(t, []int64{2, 0}, []int64{queue.Pending, queue.Running})
	require.InDelta(t, 2*time.Hour, queue.OldestAge, float64(time.Minute), "a waiting job")

	job, err := c.ClaimJob(t.Context(), "metrics", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, old, job.Document.ID)
	queue = read()
	require.Equal(t, []int64{1, 1}, []int64{queue.Pending, queue.Running})
	require.InDelta(t, 2*time.Hour, queue.OldestAge, float64(time.Minute), "a running job")

	require.NoError(t, c.FailJob(t.Context(), *job, "synthetic failure"))
	queue = read()
	require.Equal(t, []int64{1, 0}, []int64{queue.Pending, queue.Running})
	require.Less(t, queue.OldestAge, time.Hour, "a finished job has no age")
}

func TestClaimCountsLeasesThatEndedWithoutAResult(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	service := metrics.NewServiceForJobs(func() metrics.JobQueue { return metrics.JobQueue{} })
	ctx := metrics.WithService(t.Context(), service)
	claim := func() *domain.Job {
		t.Helper()
		job, err := c.ClaimJob(ctx, "metrics", time.Minute, 5)
		require.NoError(t, err)
		return job
	}
	requireExpired := func(count string) {
		t.Helper()
		var text strings.Builder
		require.NoError(t, service.Registry.WriteText(&text))
		require.Contains(t, text.String(), "\nquarry_ingest_leases_expired_total "+count+"\n")
	}
	expire := func(attempts int) {
		t.Helper()
		_, err := c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=NOW()-interval '1 second',attempts=$1`, attempts)
		require.NoError(t, err)
	}

	jobsAccept(t, c, "expiring document")
	job := claim()
	requireExpired("0")
	require.NoError(t, c.RetryJob(ctx, *job, 0, "synthetic failure"))
	job = claim()
	require.NotNil(t, job)
	require.NoError(t, c.ReleaseJob(ctx, *job))
	require.NotNil(t, claim())
	requireExpired("0")

	expire(1)
	require.NotNil(t, claim())
	requireExpired("1")
	require.Nil(t, claim(), "the lease of the job is valid")
	requireExpired("1")

	// The claim ends a job without attempts left, and no worker sees it.
	expire(5)
	require.Nil(t, claim())
	requireExpired("2")
}

func TestIngestJobQueueUsesIndexesAmongFinishedJobs(t *testing.T) {
	if testing.Short() {
		t.Skip("writes one million rows")
	}
	c := jobsDatabase(t)
	ctx := t.Context()
	_, err := c.Pool.Exec(ctx, `ALTER TABLE ingest_jobs SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	// The rows have no documents, so the foreign key must not be checked.
	require.NoError(t, pgx.BeginFunc(ctx, c.Pool, func(tx pgx.Tx) error {
		for _, statement := range []string{
			`SET LOCAL session_replication_role = replica`,
			`INSERT INTO ingest_jobs(document_id) SELECT gen_random_uuid() FROM generate_series(1,1000000)`,
			`DELETE FROM ingest_jobs`,
			// Written after the finished jobs, these keep the space of the others in the table.
			`INSERT INTO ingest_jobs(document_id,created_at) SELECT gen_random_uuid(),NOW()-interval '1 hour' FROM generate_series(1,20)`,
			`INSERT INTO ingest_jobs(document_id,state,lease_until) SELECT gen_random_uuid(),'running',NOW()+interval '1 hour' FROM generate_series(1,5)`,
		} {
			if _, execErr := tx.Exec(ctx, statement); execErr != nil {
				return execErr
			}
		}
		return nil
	}))
	_, err = c.Pool.Exec(ctx, `VACUUM (ANALYZE) ingest_jobs`)
	require.NoError(t, err)

	start := time.Now()
	queue, err := c.IngestJobQueue(ctx)
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second)
	require.Equal(t, []int64{20, 5}, []int64{queue.Pending, queue.Running})
	require.InDelta(t, time.Hour, queue.OldestAge, float64(5*time.Minute))

	rows, err := c.Pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS) `+ingestJobQueueQuery)
	require.NoError(t, err)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	plan := strings.Join(lines, "\n")
	t.Log(plan)
	require.Contains(t, plan, "idx_ingest_jobs_ready")
	require.Contains(t, plan, "idx_ingest_jobs_lease")
	require.NotContains(t, plan, "Seq Scan")
}
