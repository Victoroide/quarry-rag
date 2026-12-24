package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

const testLease = 2 * time.Minute

var errDatabaseDown = errors.New("connection reset by peer")

// leaseDatabase simulates the leases of PostgreSQL, which has its own clock. It records every start of
// a provider call, a vector write or a state change that comes after the last lease its client confirmed.
type leaseDatabase struct {
	mu    sync.Mutex
	begin time.Time
	// skew is how far the clock of the database is ahead of the clock of the service.
	skew  time.Duration
	until time.Time
	// renewal decides the n-th renewal, which starts at the given time since the begin. Nil means success.
	renewal func(ctx context.Context, n int, at time.Duration) (bool, error)
	// answer is how long the answer of a renewal takes after the database applied it.
	answer time.Duration
	// closed keeps the job from being claimed again.
	closed bool
	// down reports whether the database refuses connections at the given time since the begin.
	down func(at time.Duration) bool
	// confirmed is the end of the last lease whose confirmation reached the client in time.
	confirmed time.Time
	pending   bool
	attempts  int
	renewals  []time.Duration
	calls     int
	lastCall  time.Duration
	late      []string
	changes   []string
	reason    string
}

func newLeaseDatabase() *leaseDatabase {
	return &leaseDatabase{begin: time.Now(), pending: true}
}

func (d *leaseDatabase) at() time.Duration { return time.Since(d.begin) }
func (d *leaseDatabase) now() time.Time    { return time.Now().Add(d.skew) }
func (d *leaseDatabase) refused() bool     { return d.down != nil && d.down(d.at()) }

// start records the start of one piece of work. The caller holds no lock.
func (d *leaseDatabase) start(what string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !time.Now().Before(d.confirmed) {
		d.late = append(d.late, fmt.Sprintf("%s at %s", what, d.at()))
	}
}

func (d *leaseDatabase) call(ctx context.Context, what string, duration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.start(what)
	d.mu.Lock()
	d.calls++
	d.lastCall = d.at()
	d.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(duration):
		return nil
	}
}

// claimLease takes the lease when it is free.
func (d *leaseDatabase) claimLease(maxAttempts int) (attempt int, ok bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refused() {
		return 0, false, errDatabaseDown
	}
	if d.closed {
		return 0, false, nil
	}
	if !d.pending && (d.until.IsZero() || d.now().Before(d.until)) {
		return 0, false, nil
	}
	if d.attempts >= maxAttempts {
		d.pending, d.until, d.reason = false, time.Time{}, "exceeded maximum attempts"
		return 0, false, nil
	}
	d.pending = false
	d.attempts++
	d.until = d.now().Add(testLease)
	d.confirmed = time.Now().Add(testLease)
	return d.attempts, true, nil
}

func (d *leaseDatabase) renew(ctx context.Context, attempt int) (bool, error) {
	started := time.Now()
	d.mu.Lock()
	if !started.Before(d.confirmed) {
		d.late = append(d.late, fmt.Sprintf("renewal at %s", d.at()))
	}
	d.renewals = append(d.renewals, d.at())
	n, at, renewal, refused := len(d.renewals), d.at(), d.renewal, d.refused()
	d.mu.Unlock()
	if refused {
		return false, errDatabaseDown
	}
	if renewal != nil {
		if ok, err := renewal(ctx, n, at); err != nil || !ok {
			return ok, err
		}
	}
	if !d.extend(attempt) {
		return false, nil
	}
	time.Sleep(d.answer)
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Now().Before(d.confirmed) {
		d.confirmed = started.Add(testLease)
	}
	return true, nil
}

// extend applies a renewal the way the real store does: only to a live lease.
func (d *leaseDatabase) extend(attempt int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.attempts != attempt || !d.now().Before(d.until) {
		return false
	}
	d.until = d.now().Add(testLease)
	return true
}

func (d *leaseDatabase) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
}

// change applies a state change the way the real store does: only under a live lease.
func (d *leaseDatabase) change(ctx context.Context, attempt int, what string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.start(what)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refused() {
		return errDatabaseDown
	}
	if d.attempts != attempt || !d.now().Before(d.until) {
		return domain.ErrJobNotOwned
	}
	d.changes = append(d.changes, what)
	d.until = time.Time{}
	return nil
}

func (d *leaseDatabase) requireNoLateWork(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	require.Empty(t, d.late, "work started after the last confirmed lease ended")
}

// leaseJobStore is the job queue over a leaseDatabase with one document.
type leaseJobStore struct {
	*leaseTestStore
	db *leaseDatabase
}

func (s *leaseJobStore) ClaimJob(_ context.Context, owner string, _ time.Duration, maxAttempts int) (*domain.Job, error) {
	attempt, ok, err := s.db.claimLease(maxAttempts)
	if err != nil || !ok {
		return nil, err
	}
	return &domain.Job{Document: domain.Document{ID: logDocumentID, Content: logContent}, Attempts: attempt, LeaseOwner: owner}, nil
}

func (s *leaseJobStore) HeartbeatJob(ctx context.Context, j domain.Job, _ time.Duration) (bool, error) {
	return s.db.renew(ctx, j.Attempts)
}

func (s *leaseJobStore) CompleteJob(ctx context.Context, j domain.Job, _ []domain.Chunk, _ domain.IndexObservation) (bool, error) {
	err := s.db.change(ctx, j.Attempts, "completed")
	return err == nil, err
}

func (*leaseJobStore) PostponeJob(context.Context, domain.Job, time.Duration, string) error {
	return nil
}

func (s *leaseJobStore) RetryJob(ctx context.Context, j domain.Job, _ time.Duration, _ string) error {
	return s.db.change(ctx, j.Attempts, "retried")
}

func (s *leaseJobStore) FailJob(ctx context.Context, j domain.Job, _ string) error {
	return s.db.change(ctx, j.Attempts, "failed")
}

func (s *leaseJobStore) ReleaseJob(ctx context.Context, j domain.Job) error {
	return s.db.change(ctx, j.Attempts, "released")
}

// embedChunks embeds one chunk with each call and then writes the vectors.
func embedChunks(db *leaseDatabase, chunks int, each time.Duration) func(context.Context) error {
	return func(ctx context.Context) error {
		for range chunks {
			if err := db.call(ctx, "provider call", each); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		db.start("vector write")
		return nil
	}
}

func startLeaseWorker(t *testing.T, db *leaseDatabase, run func(context.Context) error) *Worker {
	store := &leaseJobStore{leaseTestStore: leaseStore(0), db: db}
	w := New(store, []pipeline.Stage{leaseTestStage{run}}, nil,
		Options{Workers: 1, MaxAttempts: 5, Lease: testLease, JobTimeout: 15 * time.Minute, PollInterval: time.Second, Owner: "worker"})
	w.Start(t.Context())
	t.Cleanup(w.Shutdown)
	return w
}

func logLines(records []map[string]any, message string) []map[string]any {
	var lines []map[string]any
	for _, record := range records {
		if record["msg"] == message {
			lines = append(lines, record)
		}
	}
	return lines
}

func failRenewals(numbers ...int) func(context.Context, int, time.Duration) (bool, error) {
	return func(_ context.Context, n int, _ time.Duration) (bool, error) {
		if slices.Contains(numbers, n) {
			return false, errDatabaseDown
		}
		return true, nil
	}
}

func TestRepeatedOutagesCompleteInOneAttempt(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.down = func(at time.Duration) bool {
			return at >= 20*time.Second && (at-20*time.Second)%(4*time.Minute) < 45*time.Second
		}
		w := startLeaseWorker(t, db, embedChunks(db, 300, 2*time.Second))
		time.Sleep(2 * time.Hour)
		w.Shutdown()
		t.Logf("attempts=%d calls=%d changes=%v reason=%q", db.attempts, db.calls, db.changes, db.reason)
		db.requireNoLateWork(t)
		require.Equal(t, 1, db.attempts)
		require.Equal(t, 300, db.calls)
		require.Equal(t, []string{"completed"}, db.changes)
	})
	require.Len(t, logLines(logs(), "renew ingestion lease"), 3, "one line for each of the three outages")
}

// The attempt survives wherever the outages fall, as long as the database accepts the claim and the completion.
func TestOutagesAtAnyPhaseKeepTheAttempt(t *testing.T) {
	const period, length, work = 4 * time.Minute, 45 * time.Second, 10 * time.Minute
	for phase := 5 * time.Second; phase < period; phase += 5 * time.Second {
		down := func(at time.Duration) bool { return at >= phase && (at-phase)%period < length }
		if down(work) {
			continue
		}
		t.Run(phase.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.down = down
				startLeaseWorker(t, db, embedChunks(db, 300, work/300))
				time.Sleep(2 * time.Hour)
				t.Logf("attempts=%d calls=%d changes=%v reason=%q", db.attempts, db.calls, db.changes, db.reason)
				db.requireNoLateWork(t)
				require.Equal(t, 300, db.calls)
				require.Equal(t, []string{"completed"}, db.changes)
			})
		})
	}
}

func TestOneFailedRenewalKeepsTheAttempt(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = failRenewals(1)
		w := startLeaseWorker(t, db, embedChunks(db, 300, time.Second))
		time.Sleep(time.Hour)
		w.Shutdown()
		db.requireNoLateWork(t)
		require.Equal(t, 1, db.attempts)
		require.Equal(t, 300, db.calls)
		require.Equal(t, []string{"completed"}, db.changes)
		require.Equal(t, []time.Duration{40 * time.Second, 50 * time.Second, 90 * time.Second}, db.renewals[:3])
	})
	lines := logLines(logs(), "renew ingestion lease")
	require.Len(t, lines, 1)
	require.Equal(t, "WARN", lines[0]["level"])
	require.Empty(t, logLines(logs(), "ingestion attempt ended with its lease"))
}

func TestFailedRenewalsStopTheWorkBeforeTheLeaseEnds(t *testing.T) {
	stalled := func(ctx context.Context, _ int, _ time.Duration) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}
	tests := []struct {
		name    string
		renewal func(context.Context, int, time.Duration) (bool, error)
		answer  time.Duration
		// lease is when the last confirmed lease ends.
		lease time.Duration
	}{
		{name: "every renewal fails", lease: testLease,
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }},
		{name: "every renewal stalls", lease: testLease, renewal: stalled},
		{name: "renewals fail after one success", lease: 40*time.Second + testLease,
			renewal: func(_ context.Context, n int, _ time.Duration) (bool, error) {
				if n == 1 {
					return true, nil
				}
				return false, errDatabaseDown
			}},
		{name: "a slow success counts from its start", lease: 40*time.Second + testLease,
			renewal: func(_ context.Context, n int, _ time.Duration) (bool, error) {
				if n == 1 {
					time.Sleep(30 * time.Second)
					return true, nil
				}
				return false, errDatabaseDown
			}},
		{name: "the answer of a renewal arrives too late", lease: testLease, answer: 85 * time.Second},
	}
	for _, skew := range []time.Duration{0, 10 * time.Minute, -10 * time.Minute} {
		for _, tc := range tests {
			t.Run(fmt.Sprintf("%s, database clock %s ahead", tc.name, skew), func(t *testing.T) {
				logs := captureJSONLogs(t)
				synctest.Test(t, func(t *testing.T) {
					db := newLeaseDatabase()
					db.skew = skew
					db.renewal = tc.renewal
					db.answer = tc.answer
					stopped := make(chan time.Duration, 1)
					w := startLeaseWorker(t, db, func(ctx context.Context) error {
						err := embedChunks(db, 10000, 100*time.Millisecond)(ctx)
						stopped <- db.at()
						db.close()
						return err
					})
					end := <-stopped
					t.Logf("lease ends at %s, work stopped at %s, last call at %s, renewals at %v", tc.lease, end, db.lastCall, db.renewals)
					require.Less(t, end, tc.lease)
					require.GreaterOrEqual(t, end, tc.lease-tc.lease/60, "the valid lease is used")
					time.Sleep(10 * time.Minute)
					w.Shutdown()
					db.requireNoLateWork(t)
					require.Empty(t, db.changes)
				})
				require.Len(t, logLines(logs(), "renew ingestion lease"), 1)
			})
		}
	}
}

func TestStalledRenewalLeavesTimeForAnotherOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(ctx context.Context, n int, _ time.Duration) (bool, error) {
			if n == 1 {
				<-ctx.Done()
				return false, ctx.Err()
			}
			return true, nil
		}
		w := startLeaseWorker(t, db, embedChunks(db, 300, time.Second))
		time.Sleep(time.Hour)
		w.Shutdown()
		db.requireNoLateWork(t)
		require.Equal(t, 1, db.attempts)
		require.Equal(t, 300, db.calls)
		require.Less(t, db.renewals[1], 60*time.Second, "one stalled call uses at most a quarter of the time left")
	})
}

func TestRenewalCutShortByTheEndOfTheWorkIsNoFailure(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(ctx context.Context, _ int, _ time.Duration) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}
		w := startLeaseWorker(t, db, embedChunks(db, 45, time.Second))
		time.Sleep(time.Minute)
		w.Shutdown()
		require.Equal(t, []string{"completed"}, db.changes)
		require.Equal(t, []time.Duration{40 * time.Second}, db.renewals)
	})
	require.Empty(t, logLines(logs(), "renew ingestion lease"))
}

func TestLostLeaseStopsTheWorkAtOnce(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(_ context.Context, n int, _ time.Duration) (bool, error) {
			if n == 1 {
				return false, errDatabaseDown
			}
			return false, nil
		}
		stopped := make(chan time.Duration, 1)
		w := startLeaseWorker(t, db, func(ctx context.Context) error {
			<-ctx.Done()
			require.ErrorIs(t, context.Cause(ctx), errLeaseLost)
			stopped <- db.at()
			db.close()
			return ctx.Err()
		})
		require.Equal(t, 50*time.Second, <-stopped)
		time.Sleep(10 * time.Minute)
		w.Shutdown()
		require.Empty(t, db.changes)
		require.Equal(t, []time.Duration{40 * time.Second, 50 * time.Second}, db.renewals)
	})
	require.Len(t, logLines(logs(), "renew ingestion lease"), 1)
	requireLeaseEndLine(t, logs(), "WARN", domain.ErrJobNotOwned.Error())
}

func requireLeaseEndLine(t *testing.T, records []map[string]any, level, reason string) {
	t.Helper()
	lines := logLines(records, "ingestion attempt ended with its lease")
	require.Len(t, lines, 1)
	require.Equal(t, level, lines[0]["level"])
	require.Equal(t, reason, lines[0]["error"])
}

func TestAttemptEndedByItsLeaseWritesOneLine(t *testing.T) {
	leaky := fmt.Errorf("%s: %s: %s", logDocumentID, logProvider, logContent)
	tests := []struct {
		name    string
		renewal func(context.Context, int, time.Duration) (bool, error)
		level   string
		// reason is the error of the line without and with redaction.
		reason, redacted string
	}{
		{name: "every renewal fails", level: "ERROR", reason: leaky.Error(), redacted: "operation failed",
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, leaky }},
		{name: "every renewal stalls", level: "ERROR", reason: context.DeadlineExceeded.Error(), redacted: "operation timed out",
			renewal: func(ctx context.Context, _ int, _ time.Duration) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			}},
		{name: "the job is no longer owned", level: "WARN", reason: domain.ErrJobNotOwned.Error(), redacted: "operation failed",
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, nil }},
	}
	for _, tc := range tests {
		for _, redact := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, redact %t", tc.name, redact), func(t *testing.T) {
				logs := captureJSONLogs(t)
				m := metrics.NewService(nil)
				synctest.Test(t, func(t *testing.T) {
					db := newLeaseDatabase()
					db.renewal = tc.renewal
					store := &leaseJobStore{leaseTestStore: leaseStore(0), db: db}
					job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
					require.NoError(t, err)
					// The stage reports its own error after the lease ended.
					runAttempt(t, store, Options{RedactTelemetry: redact, MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour, Metrics: m}, *job, func(ctx context.Context) error {
						<-ctx.Done()
						return leaky
					})
					require.Empty(t, db.changes)
				})
				lines := logLines(logs(), "ingestion attempt ended with its lease")
				require.Len(t, lines, 1)
				line := lines[0]
				require.Equal(t, tc.level, line["level"])
				require.EqualValues(t, 1, line["attempt"])
				require.EqualValues(t, 5, line["max_attempts"])
				if redact {
					require.Equal(t, tc.redacted, line["error"])
					require.Equal(t, "operation failed", line["cause"])
					text := fmt.Sprint(logs())
					for _, secret := range []string{logDocumentID, logProvider, logContent} {
						require.NotContains(t, text, secret)
					}
				} else {
					require.Equal(t, tc.reason, line["error"])
					require.Contains(t, line["cause"], leaky.Error())
					require.Equal(t, logDocumentID, line["document_id"])
				}
				var counted strings.Builder
				require.NoError(t, m.Registry.WriteText(&counted))
				require.NotContains(t, counted.String(), "quarry_ingest_jobs_total{", "no transition was recorded")
			})
		}
	}
}

func TestRenewedLeaseForgetsTheEarlierError(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(_ context.Context, n int, _ time.Duration) (bool, error) {
			switch n {
			case 1:
				return false, errDatabaseDown
			case 2:
				return true, nil
			default:
				time.Sleep(testLease)
				return true, nil
			}
		}
		stopped := make(chan struct{})
		startLeaseWorker(t, db, func(ctx context.Context) error {
			<-ctx.Done()
			db.close()
			close(stopped)
			return ctx.Err()
		})
		<-stopped
		time.Sleep(testLease)
	})
	requireLeaseEndLine(t, logs(), "ERROR", errLeaseLost.Error())
}

// lateCompletionStore completes the job in time and answers after the lease ended.
type lateCompletionStore struct{ *leaseJobStore }

func (s *lateCompletionStore) CompleteJob(ctx context.Context, j domain.Job, chunks []domain.Chunk, o domain.IndexObservation) (bool, error) {
	ok, err := s.leaseJobStore.CompleteJob(ctx, j, chunks, o)
	time.Sleep(testLease)
	return ok, err
}

func TestCompletedAttemptWritesNoLeaseLine(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		store := &lateCompletionStore{&leaseJobStore{leaseTestStore: leaseStore(0), db: db}}
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		runAttempt(t, store, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour}, *job, func(context.Context) error { return nil })
		require.Equal(t, []string{"completed"}, db.changes)
	})
	require.Empty(t, logLines(logs(), "ingestion attempt ended with its lease"))
}

func TestShutdownDuringRepeatedRenewals(t *testing.T) {
	tests := []struct {
		name string
		// wind is how long the stage needs to return after its context ended.
		wind    time.Duration
		renewal func(context.Context, int, time.Duration) (bool, error)
		changes []string
	}{
		{name: "between two repeats", renewal: func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }, changes: []string{"released"}},
		{name: "during a stalled call", renewal: func(ctx context.Context, _ int, _ time.Duration) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}, changes: []string{"released"}},
		{name: "the stage returns after the lease ended", wind: 2 * time.Minute,
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = tc.renewal
				w := startLeaseWorker(t, db, func(ctx context.Context) error {
					<-ctx.Done()
					time.Sleep(tc.wind)
					return ctx.Err()
				})
				time.Sleep(85 * time.Second)
				expired, cancel := context.WithCancel(t.Context())
				cancel()
				require.ErrorIs(t, w.ShutdownContext(expired), context.Canceled)
				require.Equal(t, 85*time.Second+tc.wind, db.at(), "the shutdown waits only for the stage")
				db.requireNoLateWork(t)
				require.Equal(t, tc.changes, db.changes)
			})
			require.Len(t, logLines(logs(), "renew ingestion lease"), 1)
			require.Empty(t, logLines(logs(), "update ingestion state"), "an ended lease is not released")
			if tc.changes == nil {
				requireLeaseEndLine(t, logs(), "ERROR", errDatabaseDown.Error())
			}
		})
	}
}

func TestLateClaimAnswerStartsNoWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		store := &slowClaimStore{leaseJobStore: &leaseJobStore{leaseTestStore: leaseStore(0), db: db}, delay: testLease + time.Second}
		w := New(store, []pipeline.Stage{leaseTestStage{embedChunks(db, 1, time.Second)}}, nil,
			Options{Workers: 1, MaxAttempts: 1, Lease: testLease, JobTimeout: 15 * time.Minute, PollInterval: time.Second, Owner: "worker"})
		w.Start(t.Context())
		t.Cleanup(w.Shutdown)
		time.Sleep(10 * time.Minute)
		w.Shutdown()
		db.requireNoLateWork(t)
		require.Zero(t, db.calls)
		require.Empty(t, db.changes)
	})
}

// slowClaimStore delivers the answer of a claim long after the database applied it.
type slowClaimStore struct {
	*leaseJobStore
	delay time.Duration
}

func (s *slowClaimStore) ClaimJob(ctx context.Context, owner string, lease time.Duration, maxAttempts int) (*domain.Job, error) {
	job, err := s.leaseJobStore.ClaimJob(ctx, owner, lease, maxAttempts)
	if job != nil {
		time.Sleep(s.delay)
	}
	return job, err
}

func TestNoStateChangeStartsAfterASlowCheck(t *testing.T) {
	for _, attempts := range []int{1, 5} {
		t.Run(fmt.Sprintf("attempt %d", attempts), func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
				db.attempts = attempts - 1
				store := &slowExistsStore{leaseJobStore: &leaseJobStore{leaseTestStore: leaseStore(0), db: db}, delay: 4 * time.Second}
				w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error {
					time.Sleep(117 * time.Second)
					return errors.New("provider unavailable")
				}}}, &revisionVectorRecorder{}, Options{HostedVectorManifest: true, Workers: 1, MaxAttempts: 5, Lease: testLease, JobTimeout: 15 * time.Minute, PollInterval: time.Second, Owner: "worker"})
				w.Start(t.Context())
				t.Cleanup(w.Shutdown)
				time.Sleep(testLease - time.Second)
				db.close()
				time.Sleep(10 * time.Second)
				w.Shutdown()
				db.requireNoLateWork(t)
				require.Empty(t, db.changes)
			})
			requireLeaseEndLine(t, logs(), "ERROR", errDatabaseDown.Error())
			require.Contains(t, logLines(logs(), "ingestion attempt ended with its lease")[0]["cause"], "provider unavailable")
		})
	}
}

// stalledDeleter answers the cleanup before the attempt and never the one after it.
type stalledDeleter struct {
	db      *leaseDatabase
	calls   int
	stopped time.Duration
}

func (*stalledDeleter) DeleteAllVectorsInNamespace(context.Context, string) error { return nil }

func (d *stalledDeleter) DeleteByDocID(ctx context.Context, _ string) error {
	d.calls++
	if d.calls == 1 {
		return nil
	}
	<-ctx.Done()
	d.stopped = d.db.at()
	return ctx.Err()
}

func TestFinalCleanupEndsWithTheLease(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(_ context.Context, _ int, at time.Duration) (bool, error) {
			if at == 105*time.Second {
				return true, nil // the ownership check before the cleanup
			}
			return false, errDatabaseDown
		}
		vectors := &stalledDeleter{db: db}
		store := &leaseJobStore{leaseTestStore: leaseStore(0), db: db}
		w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error {
			time.Sleep(105 * time.Second)
			return domain.Permanent(errors.New("provider refused"))
		}}}, vectors, Options{Workers: 1, MaxAttempts: 5, Lease: testLease, JobTimeout: 15 * time.Minute, PollInterval: time.Second, Owner: "worker"})
		w.Start(t.Context())
		t.Cleanup(w.Shutdown)
		time.Sleep(testLease)
		db.close()
		time.Sleep(time.Minute)
		w.Shutdown()
		require.Equal(t, 2, vectors.calls)
		require.Greater(t, vectors.stopped, 105*time.Second)
		require.Less(t, vectors.stopped, testLease)
		require.Empty(t, db.changes)
	})
	requireLeaseEndLine(t, logs(), "ERROR", errDatabaseDown.Error())
}

func TestStateChangeKeepsItsOwnLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		store := &stalledRetryStore{leaseJobStore: &leaseJobStore{leaseTestStore: leaseStore(0), db: db}}
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		runAttempt(t, store, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour}, *job, func(context.Context) error {
			time.Sleep(10 * time.Second)
			return errors.New("provider unavailable")
		})
		require.Equal(t, 10*time.Second+stateTimeout, store.stopped)
	})
}

// stalledRetryStore never answers a retry before its context ends.
type stalledRetryStore struct {
	*leaseJobStore
	stopped time.Duration
}

func (s *stalledRetryStore) RetryJob(ctx context.Context, _ domain.Job, _ time.Duration, _ string) error {
	s.db.start("retry")
	<-ctx.Done()
	s.stopped = s.db.at()
	return ctx.Err()
}

func TestStalledStateChangeEndsWithTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
		store := &stalledRetryStore{leaseJobStore: &leaseJobStore{leaseTestStore: leaseStore(0), db: db}}
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		runAttempt(t, store, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour}, *job, func(context.Context) error {
			time.Sleep(117 * time.Second)
			return errors.New("provider unavailable")
		})
		db.requireNoLateWork(t)
		require.Greater(t, store.stopped, 117*time.Second)
		require.Less(t, store.stopped, testLease)
	})
}

// slowExistsStore needs a while to say whether a document exists.
type slowExistsStore struct {
	*leaseJobStore
	delay time.Duration
}

func (s *slowExistsStore) DocumentExists(context.Context, domain.DocumentID) (bool, error) {
	time.Sleep(s.delay)
	return true, nil
}

// leaseCleanupStore is the cleanup queue over a leaseDatabase with one task.
type leaseCleanupStore struct {
	*fakeManifestStore
	db   *leaseDatabase
	task domain.VectorCleanupTask
	// claim is how long the answer of a claim takes after the database applied it.
	claim time.Duration
}

func (s *leaseCleanupStore) ClaimVectorCleanup(_ context.Context, owner string, _, _ time.Duration) (*domain.VectorCleanupTask, error) {
	attempt, ok, err := s.db.claimLease(1)
	if err != nil || !ok {
		return nil, err
	}
	time.Sleep(s.claim)
	task := s.task
	task.LeaseOwner, task.Attempts = owner, attempt
	return &task, nil
}

func (s *leaseCleanupStore) RenewVectorCleanup(ctx context.Context, task domain.VectorCleanupTask, _ time.Duration) (bool, error) {
	return s.db.renew(ctx, task.Attempts)
}

func (s *leaseCleanupStore) AdvanceVectorCleanup(ctx context.Context, _ domain.VectorCleanupTask, _ int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.db.start("progress")
	return true, nil
}

func (s *leaseCleanupStore) DeferVectorCleanup(ctx context.Context, task domain.VectorCleanupTask, state string, _ time.Duration, _ int, _ string) (bool, error) {
	err := s.db.change(ctx, task.Attempts, state)
	return err == nil, err
}

func (s *leaseCleanupStore) ReleaseVectorCleanup(ctx context.Context, task domain.VectorCleanupTask) error {
	return s.db.change(ctx, task.Attempts, "released")
}

func (s *leaseCleanupStore) CompleteVectorCleanup(ctx context.Context, task domain.VectorCleanupTask) (bool, error) {
	err := s.db.change(ctx, task.Attempts, "completed")
	return err == nil, err
}

// slowVectors deletes one page in the given time and needs wind to return after its context ended.
type slowVectors struct {
	db         *leaseDatabase
	each, wind time.Duration
}

func (v *slowVectors) DeleteVectorIDs(ctx context.Context, _ string, _ []string) error {
	err := v.db.call(ctx, "vector delete", v.each)
	if err != nil {
		time.Sleep(v.wind)
	}
	return err
}

func (*slowVectors) FetchPresentVectorIDs(context.Context, string, []string) ([]string, error) {
	return nil, nil
}

func (*slowVectors) ListPrefixVectorIDs(context.Context, string, string, int, string) (ids []string, next string, supported bool, err error) {
	return nil, "", false, nil
}

func leaseSweeper(db *leaseDatabase, vectors int, claim, wind time.Duration) *Sweeper {
	store := &leaseCleanupStore{fakeManifestStore: newFakeManifestStore(), db: db, claim: claim,
		task: domain.VectorCleanupTask{RevisionID: "revision", State: "verifying", VectorIDs: make([]string, vectors)}}
	return NewSweeper(store, &slowVectors{db: db, each: time.Second, wind: wind},
		SweepOptions{Owner: "sweeper", Lease: testLease, PageSize: 1, HasWriteFence: true})
}

func TestCleanupKeepsItsLeaseAfterAFailedRenewal(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = failRenewals(1, 2, 3)
		report, err := leaseSweeper(db, 300, 0, 0).SweepOnce(t.Context())
		require.NoError(t, err)
		db.requireNoLateWork(t)
		require.Equal(t, 1, report.TasksCompleted)
		require.Equal(t, 300, db.calls)
		require.Equal(t, []string{"completed"}, db.changes)
		require.Equal(t, []time.Duration{40 * time.Second, 50 * time.Second, 60 * time.Second, 70 * time.Second, 110 * time.Second}, db.renewals[:5])
	})
	require.Len(t, logLines(logs(), "renew vector cleanup lease"), 1)
}

func TestCleanupStopsBeforeItsLeaseEnds(t *testing.T) {
	tests := []struct {
		name    string
		renewal func(context.Context, int, time.Duration) (bool, error)
		// from and to bound the time at which the cleanup stops.
		from, to time.Duration
		lines    int
		// level is the level of the line that reports the end.
		level string
	}{
		{name: "every renewal fails", from: testLease - 2*time.Second, to: testLease, lines: 1, level: "ERROR",
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }},
		{name: "every renewal stalls", from: testLease - 2*time.Second, to: testLease, lines: 1, level: "ERROR",
			renewal: func(ctx context.Context, _ int, _ time.Duration) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			}},
		{name: "the lease is lost", from: 40 * time.Second, to: 40*time.Second + 1, level: "WARN",
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = tc.renewal
				_, err := leaseSweeper(db, 1000, 0, 0).SweepOnce(t.Context())
				require.NoError(t, err)
				t.Logf("stopped at %s, last call at %s, renewals at %v", db.at(), db.lastCall, db.renewals)
				require.GreaterOrEqual(t, db.at(), tc.from)
				require.Less(t, db.at(), tc.to)
				db.requireNoLateWork(t)
				require.Empty(t, db.changes)
			})
			require.Len(t, logLines(logs(), "renew vector cleanup lease"), tc.lines)
			ended := logLines(logs(), "vector cleanup ended with its lease")
			require.Len(t, ended, 1)
			require.Equal(t, tc.level, ended[0]["level"])
		})
	}
}

func TestLateCleanupClaimStartsNoWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		_, err := leaseSweeper(db, 10, testLease+time.Second, 0).SweepOnce(t.Context())
		require.NoError(t, err)
		db.requireNoLateWork(t)
		require.Zero(t, db.calls)
		require.Empty(t, db.changes)
	})
}

func TestCleanupShutdownReleasesOnlyALiveLease(t *testing.T) {
	for _, tc := range []struct {
		wind    time.Duration
		changes []string
	}{{wind: 0, changes: []string{"released"}}, {wind: testLease}} {
		t.Run(tc.wind.String(), func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(85500*time.Millisecond, cancel)
				_, _ = leaseSweeper(db, 1000, 0, tc.wind).SweepOnce(ctx)
				db.requireNoLateWork(t)
				require.Equal(t, tc.changes, db.changes)
			})
			require.Empty(t, logLines(logs(), "release vector cleanup lease"), "an ended lease is not released")
		})
	}
}

// stalledReleaseStore never answers a release before its context ends.
type stalledReleaseStore struct {
	*leaseCleanupStore
	stopped time.Duration
}

func (s *stalledReleaseStore) ReleaseVectorCleanup(ctx context.Context, _ domain.VectorCleanupTask) error {
	s.db.start("release")
	<-ctx.Done()
	s.stopped = s.db.at()
	return ctx.Err()
}

func TestStalledCleanupReleaseEndsWithTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
		sweeper := leaseSweeper(db, 1000, 0, 0)
		store := &stalledReleaseStore{leaseCleanupStore: sweeper.store.(*leaseCleanupStore)}
		sweeper.store = store
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(117500*time.Millisecond, cancel)
		_, _ = sweeper.SweepOnce(ctx)
		db.requireNoLateWork(t)
		require.Greater(t, store.stopped, 117500*time.Millisecond)
		require.Less(t, store.stopped, testLease)
	})
}

// process runs one attempt whose claim was sent now.
func (w *Worker) process(ctx context.Context, job domain.Job) {
	w.processClaimed(ctx, job, time.Now())
}
