package metrics

import (
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExpositionFormat(t *testing.T) {
	r := NewRegistry()
	r.NewGaugeFunc("z_pending", "Pending jobs.", func() float64 { return 3 })
	c := r.NewCounterVec("a_requests_total", "Requests.", "route", "code")
	c.WithLabelValues("GET /z", "200").Inc()
	c.WithLabelValues("GET /a", "500").Add(2)
	h := r.NewHistogramVec("b_duration_seconds", "Duration.", []float64{0.1, 1}, "stage")
	h.WithLabelValues("embed").Observe(0.5)
	var b strings.Builder
	require.NoError(t, r.WriteText(&b))
	require.Equal(t, `# HELP a_requests_total Requests.
# TYPE a_requests_total counter
a_requests_total{route="GET /a",code="500"} 2
a_requests_total{route="GET /z",code="200"} 1
# HELP b_duration_seconds Duration.
# TYPE b_duration_seconds histogram
b_duration_seconds_bucket{stage="embed",le="0.1"} 0
b_duration_seconds_bucket{stage="embed",le="1"} 1
b_duration_seconds_bucket{stage="embed",le="+Inf"} 1
b_duration_seconds_sum{stage="embed"} 0.5
b_duration_seconds_count{stage="embed"} 1
# HELP z_pending Pending jobs.
# TYPE z_pending gauge
z_pending 3
`, b.String())
	require.ErrorIs(t, r.WriteText(metricErrorWriter{}), io.ErrClosedPipe)
}

type metricErrorWriter struct{}

func (metricErrorWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestLabelEscaping(t *testing.T) {
	r := NewRegistry()
	r.NewCounterVec("requests_total", "Requests.\nSecond\\line.", "route").WithLabelValues("quote\"\\\nend").Inc()
	var b strings.Builder
	require.NoError(t, r.WriteText(&b))
	require.Contains(t, b.String(), `# HELP requests_total Requests.\nSecond\\line.`)
	require.Contains(t, b.String(), `requests_total{route="quote\"\\\nend"} 1`)
}

func TestHistogramBuckets(t *testing.T) {
	r := NewRegistry()
	h := r.NewHistogramVec("duration", "Duration.", []float64{1, 2}, "stage")
	for _, v := range []float64{0.5, 1, 1.5, 3} {
		h.WithLabelValues("x").Observe(v)
	}
	var b strings.Builder
	require.NoError(t, r.WriteText(&b))
	for _, line := range []string{`duration_bucket{stage="x",le="1"} 2`, `duration_bucket{stage="x",le="2"} 3`, `duration_bucket{stage="x",le="+Inf"} 4`, `duration_sum{stage="x"} 6`, `duration_count{stage="x"} 4`} {
		require.Contains(t, b.String(), line)
	}
}

func TestConcurrentCollection(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounterVec("requests_total", "Requests.", "code")
	h := r.NewHistogramVec("duration", "Duration.", []float64{1})
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 100 {
				c.WithLabelValues("200").Inc()
				h.WithLabelValues().Observe(0.5)
				require.NoError(t, r.WriteText(io.Discard))
			}
		})
	}
	wg.Wait()
	var b strings.Builder
	require.NoError(t, r.WriteText(&b))
	require.Contains(t, b.String(), `requests_total{code="200"} 1000`)
	require.Contains(t, b.String(), "duration_count 1000")
}

func TestCachedGauge(t *testing.T) {
	now := time.Unix(100, 0)
	calls := 0
	fail := false
	read := cachedGauge(10*time.Second, func() (float64, error) {
		calls++
		if fail {
			return 0, errors.New("unavailable")
		}
		return float64(calls), nil
	}, func() time.Time { return now })
	require.Equal(t, 1.0, read())
	now = now.Add(9 * time.Second)
	require.Equal(t, 1.0, read())
	require.Equal(t, 1, calls)
	now = now.Add(time.Second)
	require.Equal(t, 2.0, read())
	fail = true
	now = now.Add(10 * time.Second)
	require.Equal(t, 2.0, read())
	require.Equal(t, 2.0, read())
	require.Equal(t, 3, calls)
}

func TestScrapesDoNotWaitForASlowDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int64 // A refresh can still run while the test reads it.
		service := NewServiceForJobs(CachedGauge(10*time.Second, func() (JobQueue, error) {
			read := reads.Add(1)
			if read > 1 {
				time.Sleep(5 * time.Second)
			}
			if read == 3 {
				return JobQueue{}, errors.New("unavailable")
			}
			return JobQueue{Known: true, Pending: read, Running: 2, OldestAge: 90 * time.Second}, nil
		}))
		scrape := func(wait time.Duration, pending string) {
			t.Helper()
			start := time.Now()
			var text strings.Builder
			require.NoError(t, service.Registry.WriteText(&text))
			require.Equal(t, wait, time.Since(start))
			require.Contains(t, text.String(), "\nquarry_ingest_jobs_pending "+pending+"\n")
			require.Contains(t, text.String(), "\nquarry_ingest_jobs_running 2\n")
			require.Contains(t, text.String(), "\nquarry_ingest_oldest_job_age_seconds 90\n")
		}
		scrape(0, "1")
		time.Sleep(10 * time.Second)
		scrape(time.Second, "1") // One wait for the three gauges, and then the last values.
		scrape(0, "1")
		require.EqualValues(t, 2, reads.Load(), "one refresh runs at a time")
		time.Sleep(5 * time.Second)
		scrape(0, "2")
		time.Sleep(10 * time.Second)
		scrape(time.Second, "2")
		time.Sleep(5 * time.Second)
		scrape(0, "2") // The failed refresh keeps the last values.
		require.EqualValues(t, 3, reads.Load())
	})
}

func TestJobGaugesAreUnknownBeforeTheFirstRead(t *testing.T) {
	service := NewServiceForJobs(CachedGauge(time.Minute, func() (JobQueue, error) { return JobQueue{}, errors.New("unavailable") }))
	var text strings.Builder
	require.NoError(t, service.Registry.WriteText(&text))
	for _, name := range []string{"quarry_ingest_jobs_pending", "quarry_ingest_jobs_running", "quarry_ingest_oldest_job_age_seconds"} {
		require.Contains(t, text.String(), "\n"+name+" NaN\n")
	}
	for _, sample := range []string{"leases_expired_total", `jobs_total{result="completed"}`, `jobs_total{result="failed"}`} {
		require.Contains(t, text.String(), "\nquarry_ingest_"+sample+" 0\n", "an alert needs the series before its first increase")
	}
}
