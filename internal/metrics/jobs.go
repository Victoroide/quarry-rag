package metrics

import (
	"math"
	"time"
)

// JobQueue describes the unfinished ingestion jobs of the shared database. The
// zero value means that they were never read.
type JobQueue struct {
	Known            bool
	Pending, Running int64
	// OldestAge is the time since the oldest job was accepted, zero without jobs.
	OldestAge time.Duration
}

// NewServiceForJobs creates the fixed metric families with gauges for the queue
// that read returns. The series that an alert compares over time exist from the
// start, because Prometheus sees no increase in the first sample of a series.
func NewServiceForJobs(read func() JobQueue) *Service {
	gauge := func(value func(JobQueue) float64) func() float64 {
		return func() float64 {
			if queue := read(); queue.Known {
				return value(queue)
			}
			return math.NaN()
		}
	}
	service := newService(
		gauge(func(q JobQueue) float64 { return float64(q.Pending) }),
		gauge(func(q JobQueue) float64 { return float64(q.Running) }),
		gauge(func(q JobQueue) float64 { return q.OldestAge.Seconds() }),
	)
	service.IngestLeasesExpired.WithLabelValues()
	for _, result := range []string{"completed", "retried", "postponed", "failed", "released"} {
		service.IngestJobs.WithLabelValues(result)
	}
	return service
}
