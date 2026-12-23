package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/Victoroide/quarry-rag/internal/metrics"
)

// A finished job leaves the table, so every row is waiting or running. Each half
// can use the partial index of its state, also while finished rows take up space.
const ingestJobQueueQuery = `SELECT count(*) FILTER (WHERE state='pending'), count(*) FILTER (WHERE state='running'),
		COALESCE(GREATEST(EXTRACT(EPOCH FROM clock_timestamp()-min(created_at)),0),0)::float8
	FROM (
		SELECT state,created_at FROM ingest_jobs WHERE state='pending'
		UNION ALL
		SELECT state,created_at FROM ingest_jobs WHERE state='running'
	) unfinished`

// IngestJobQueue counts the waiting jobs, with those that wait for a retry, and the
// running ones, and reads the age of the oldest of them, all at one moment.
func (c *Client) IngestJobQueue(ctx context.Context) (metrics.JobQueue, error) {
	queue := metrics.JobQueue{Known: true}
	var seconds float64
	if err := c.Pool.QueryRow(ctx, ingestJobQueueQuery).Scan(&queue.Pending, &queue.Running, &seconds); err != nil {
		return metrics.JobQueue{}, fmt.Errorf("postgres: read ingestion job queue: %w", err)
	}
	queue.OldestAge = time.Duration(seconds * float64(time.Second))
	return queue, nil
}
