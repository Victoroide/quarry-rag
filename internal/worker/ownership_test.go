package worker

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

var errProviderRefused = errors.New("provider refused the input")

// ownershipStore is the job queue of a leaseDatabase that also keeps detected text and the last reason.
type ownershipStore struct {
	*leaseJobStore
	reason string
	text   string
}

func newOwnershipStore(db *leaseDatabase) *ownershipStore {
	return &ownershipStore{leaseJobStore: &leaseJobStore{leaseTestStore: leaseStore(0), db: db}}
}

func (s *ownershipStore) FailJob(ctx context.Context, j domain.Job, reason string) error {
	err := s.leaseJobStore.FailJob(ctx, j, reason)
	if err == nil {
		s.reason = reason
	}
	return err
}

func (s *ownershipStore) StoreOCRText(_ context.Context, _ domain.Job, text string) error {
	s.db.start("text storage")
	s.text = text
	return nil
}

// stallRenewals gives the renewals with the numbers from first to last no answer.
func stallRenewals(first, last int) func(context.Context, int, time.Duration) (bool, error) {
	return func(ctx context.Context, n int, _ time.Duration) (bool, error) {
		if n >= first && n <= last {
			<-ctx.Done()
			return false, ctx.Err()
		}
		return true, nil
	}
}

// ownershipFaults are the faults that end while the lease of the job is valid.
var ownershipFaults = []struct {
	name  string
	apply func(*leaseDatabase)
	// within is how long the checks may take until one succeeds.
	within time.Duration
}{
	{name: "one refused request", apply: func(db *leaseDatabase) { db.renewal = failRenewals(1) }, within: firstCheckWait},
	{name: "an outage of 45 seconds", apply: func(db *leaseDatabase) {
		db.down = func(at time.Duration) bool { return at >= 10*time.Second && at < 55*time.Second }
	}, within: 45*time.Second + stateTimeout},
	{name: "four requests without an answer", apply: func(db *leaseDatabase) { db.renewal = stallRenewals(1, 4) }, within: 4 * (stateTimeout + time.Second)},
}

func TestFinalFailureOutlastsAFailedOwnershipCheck(t *testing.T) {
	for _, tc := range ownershipFaults {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				tc.apply(db)
				store := newOwnershipStore(db)
				job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
				require.NoError(t, err)
				runAttempt(t, store, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour}, *job, func(context.Context) error {
					time.Sleep(10 * time.Second)
					return domain.Permanent(errProviderRefused)
				})
				t.Logf("ended at %s, changes=%v reason=%q checks=%v", db.at(), db.changes, store.reason, db.renewals)
				db.requireNoLateWork(t)
				require.Equal(t, []string{"failed"}, db.changes)
				require.LessOrEqual(t, db.at(), 10*time.Second+tc.within)
				require.Contains(t, store.reason, errProviderRefused.Error())
			})
			require.Len(t, logLines(logs(), "ingestion failed"), 1)
			require.Empty(t, logLines(logs(), "update ingestion state"))
			requireRepeatLines(t, logs(), "owned")
		})
	}
}

func TestTextDetectionOutlastsAFailedOwnershipCheck(t *testing.T) {
	for _, tc := range ownershipFaults {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				tc.apply(db)
				if db.down != nil {
					db.down = func(at time.Duration) bool { return at < 45*time.Second }
				}
				store := newOwnershipStore(db)
				db.attempts, db.pending = 1, false
				db.until, db.confirmed = db.now().Add(testLease), time.Now().Add(testLease)
				detections := 0
				w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error { return nil }}}, nil,
					Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour, OCR: ocrFunc(func(context.Context, string) (string, error) {
						db.start("text detection")
						detections++
						return "Detected text", nil
					})})
				w.process(t.Context(), ocrJob())
				t.Logf("ended at %s, changes=%v checks=%v", db.at(), db.changes, db.renewals)
				db.requireNoLateWork(t)
				require.Equal(t, []string{"completed"}, db.changes)
				require.Equal(t, 1, detections)
				require.LessOrEqual(t, db.at(), tc.within)
				require.Equal(t, "Detected text", store.text)
			})
		})
	}
}

func TestLostJobAtTheOwnershipCheckEndsAtOnceAndNamesTheCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		renewal func(context.Context, int, time.Duration) (bool, error)
		end     time.Duration
	}{
		{name: "first answer", end: 10 * time.Second,
			renewal: func(context.Context, int, time.Duration) (bool, error) { return false, nil }},
		{name: "after a refused request", end: 10*time.Second + firstCheckWait,
			renewal: func(_ context.Context, n int, _ time.Duration) (bool, error) {
				if n == 1 {
					return false, errDatabaseDown
				}
				return false, nil
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = tc.renewal
				store := newOwnershipStore(db)
				job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
				require.NoError(t, err)
				runAttempt(t, store, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour}, *job, func(context.Context) error {
					time.Sleep(10 * time.Second)
					return domain.Permanent(errProviderRefused)
				})
				require.Empty(t, db.changes)
				require.Equal(t, tc.end, db.at())
			})
			requireLeaseEndLine(t, logs(), "WARN", domain.ErrJobNotOwned.Error())
			line := logLines(logs(), "ingestion attempt ended with its lease")[0]
			require.EqualValues(t, 1, line["attempt"])
			require.Contains(t, line["cause"], errProviderRefused.Error())
		})
	}
}

// requireRepeatLines checks that a series of repeated checks writes one line at its begin and one at its end.
func requireRepeatLines(t *testing.T, records []map[string]any, result string) {
	t.Helper()
	begin, end := logLines(records, "ownership check failed, repeating it"), logLines(records, "repeated ownership check ended")
	require.Len(t, begin, 1)
	require.Equal(t, "WARN", begin[0]["level"])
	require.NotEmpty(t, begin[0]["error"])
	require.Len(t, end, 1)
	require.Equal(t, "INFO", end[0]["level"])
	require.Equal(t, result, end[0]["result"])
	for _, line := range []map[string]any{begin[0], end[0]} {
		require.EqualValues(t, 1, line["attempt"])
		require.Equal(t, logDocumentID, line["document_id"])
	}
}

func TestOwnershipChecksThatNeverSucceedEndWithTheLease(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lost makes the renewal at 40 seconds answer that the job belongs to another worker.
		lost   bool
		result string
	}{
		{name: "every check fails", result: "lease ended"},
		{name: "a renewal reports the job lost", lost: true, result: "lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = func(_ context.Context, _ int, at time.Duration) (bool, error) {
					if tc.lost && at == testLease/3 {
						return false, nil
					}
					return false, errDatabaseDown
				}
				store := newOwnershipStore(db)
				job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
				require.NoError(t, err)
				vectors := &stalledDeleter{db: db}
				w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error {
					time.Sleep(10 * time.Second)
					return domain.Permanent(errProviderRefused)
				}}}, vectors, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour})
				w.process(t.Context(), *job)
				t.Logf("ended at %s, checks=%v", db.at(), db.renewals)
				db.requireNoLateWork(t)
				require.Empty(t, db.changes)
				require.Equal(t, 1, vectors.calls, "only the cleanup before the attempt ran")
				if tc.lost {
					require.Equal(t, testLease/3, db.at())
				} else {
					require.Equal(t, testLease-testLease/100, db.at())
					last := db.renewals[len(db.renewals)-2:]
					require.LessOrEqual(t, last[1]-last[0], stateTimeout, "the wait has a maximum")
					require.Less(t, last[1], db.at(), "no check starts after the end")
				}
			})
			requireRepeatLines(t, logs(), tc.result)
			if tc.lost {
				requireLeaseEndLine(t, logs(), "WARN", domain.ErrJobNotOwned.Error())
				return
			}
			lines := logLines(logs(), "update ingestion state")
			require.Len(t, lines, 1)
			require.Equal(t, errDatabaseDown.Error(), lines[0]["error"])
			require.Contains(t, lines[0]["cause"], errProviderRefused.Error())
		})
	}
}

// A database can answer too late for each check and still in time for the renewals, which may take longer. The lease then
// never ends, so a confirmed renewal has to end the repeats.
func TestConfirmedRenewalEndsTheRepeatedOwnershipCheck(t *testing.T) {
	for _, ocr := range []bool{false, true} {
		t.Run(fmt.Sprintf("before text detection %t", ocr), func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = func(ctx context.Context, _ int, _ time.Duration) (bool, error) {
					select {
					case <-ctx.Done():
						return false, ctx.Err()
					case <-time.After(stateTimeout + 3*time.Second):
						return true, nil
					}
				}
				store := newOwnershipStore(db)
				job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
				require.NoError(t, err)
				want := "failed"
				stage := func(context.Context) error { return domain.Permanent(errProviderRefused) }
				if ocr {
					job.Document = ocrJob().Document
					job.Document.ID = logDocumentID
					want, stage = "completed", func(context.Context) error { return nil }
				}
				w := New(store, []pipeline.Stage{leaseTestStage{stage}}, nil, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour,
					OCR: ocrFunc(func(context.Context, string) (string, error) { return "Detected text", nil })})
				ctx, cancel := context.WithTimeout(t.Context(), 4*testLease)
				defer cancel()
				w.process(ctx, *job)
				db.requireNoLateWork(t)
				require.Equal(t, []string{want}, db.changes)
				require.Less(t, db.at(), testLease, "the slot is held for less than one lease")
			})
			requireRepeatLines(t, logs(), "owned")
		})
	}
}

// The repeats hold a slot for at most one lease counted from their start, wherever an outage ends and whatever time an
// answer takes after it, also when renewals succeed and move the end of the lease.
func TestRepeatedOwnershipCheckHoldsTheSlotForOneLeaseAtMost(t *testing.T) {
	captureJSONLogs(t)
	const limit = testLease - testLease/100
	var longest time.Duration
	for _, answer := range []time.Duration{5100 * time.Millisecond, 6 * time.Second, 8 * time.Second, 15 * time.Second, 19 * time.Second, 19600 * time.Millisecond} {
		for start := time.Duration(0); start < testLease/3; start += 13 * time.Second {
			for outage := time.Duration(0); outage < testLease; outage += time.Second {
				synctest.Test(t, func(t *testing.T) {
					db := newLeaseDatabase()
					db.renewal = func(ctx context.Context, _ int, at time.Duration) (bool, error) {
						if at >= start && at < start+outage {
							return false, errDatabaseDown
						}
						select {
						case <-ctx.Done():
							return false, ctx.Err()
						case <-time.After(answer):
							return true, nil
						}
					}
					store := newOwnershipStore(db)
					job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
					require.NoError(t, err)
					ctx, cancel := context.WithTimeout(t.Context(), 4*testLease)
					defer cancel()
					w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error {
						time.Sleep(start)
						return domain.Permanent(errProviderRefused)
					}}}, nil, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour})
					w.process(ctx, *job)
					db.requireNoLateWork(t)
					held := db.at() - start
					longest = max(longest, held)
					require.LessOrEqual(t, held, limit, "answer %s, start %s, outage %s", answer, start, outage)
				})
			}
		}
	}
	t.Logf("longest time in the repeats: %s of a lease of %s", longest, testLease)
}

func TestEarlierRenewalDoesNotAnswerTheOwnershipCheck(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.down = func(at time.Duration) bool { return at > testLease/3 }
		store := newOwnershipStore(db)
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		runAttempt(t, store, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour}, *job, func(context.Context) error {
			time.Sleep(testLease/3 + time.Second)
			return domain.Permanent(errProviderRefused)
		})
		require.Equal(t, testLease/3, db.renewals[0], "a renewal was confirmed before the check")
		require.Equal(t, testLease/3+testLease-testLease/100, db.at())
		require.Empty(t, db.changes)
	})
	requireRepeatLines(t, logs(), "lease ended")
}

// refusedReleaseStore cannot save a release.
type refusedReleaseStore struct{ *ownershipStore }

func (refusedReleaseStore) ReleaseJob(context.Context, domain.Job) error { return errDatabaseDown }

func TestStopDuringTheOwnershipCheckNamesTheCauseWhenTheReleaseFails(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
		store := refusedReleaseStore{newOwnershipStore(db)}
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error { return domain.Permanent(errProviderRefused) }}}, nil,
			Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour})
		time.AfterFunc(21*time.Second, w.Shutdown)
		w.process(t.Context(), *job)
	})
	lines := logLines(logs(), "update ingestion state")
	require.Len(t, lines, 1)
	require.Equal(t, errDatabaseDown.Error(), lines[0]["error"])
	require.Contains(t, lines[0]["cause"], errProviderRefused.Error())
}

// The time limit of the attempt is no stop of the worker: the attempt counts and is retried.
func TestJobTimeoutDuringTheOwnershipCheckIsRetried(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
		store := newOwnershipStore(db)
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		job.Document = ocrJob().Document
		job.Document.ID = logDocumentID
		w := New(store, nil, nil, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: 30 * time.Second, OCR: ocrFunc(func(context.Context, string) (string, error) {
			t.Error("text detection started without a confirmed job")
			return "", nil
		})})
		w.process(t.Context(), *job)
		require.Equal(t, 30*time.Second, db.at())
		require.Equal(t, []string{"retried"}, db.changes)
	})
	requireRepeatLines(t, logs(), "attempt timed out")
}

func TestLateOwnershipAnswerStartsNoTextDetection(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		db := newLeaseDatabase()
		db.renewal = func(context.Context, int, time.Duration) (bool, error) {
			time.Sleep(testLease)
			return true, nil
		}
		store := newOwnershipStore(db)
		job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
		require.NoError(t, err)
		db.until = db.until.Add(time.Hour) // the database still accepts the renewal
		job.Document = ocrJob().Document
		w := New(store, nil, nil, Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour, OCR: ocrFunc(func(context.Context, string) (string, error) {
			t.Error("text detection started after the lease ended")
			return "", nil
		})})
		w.process(t.Context(), *job)
		require.Empty(t, db.changes)
	})
	requireLeaseEndLine(t, logs(), "ERROR", errLeaseLost.Error())
}

func TestStoppedWorkerEndsTheRepeatedOwnershipCheckAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		ocr  bool
	}{{name: "before the final failure"}, {name: "before text detection", ocr: true}} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = func(context.Context, int, time.Duration) (bool, error) { return false, errDatabaseDown }
				store := newOwnershipStore(db)
				job, err := store.ClaimJob(t.Context(), "worker", testLease, 5)
				require.NoError(t, err)
				if tc.ocr {
					job.Document = ocrJob().Document
					job.Document.ID = logDocumentID
				}
				w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error { return domain.Permanent(errProviderRefused) }}}, nil,
					Options{MaxAttempts: 5, Lease: testLease, JobTimeout: time.Hour, OCR: ocrFunc(func(context.Context, string) (string, error) {
						t.Error("text detection started without a confirmed job")
						return "", nil
					})})
				const stop = 21 * time.Second
				time.AfterFunc(stop, w.Shutdown)
				w.process(t.Context(), *job)
				require.Equal(t, stop, db.at())
				require.Equal(t, []string{"released"}, db.changes)
			})
			requireRepeatLines(t, logs(), "worker stopped")
		})
	}
}

func TestRepeatedOwnershipCheckWithTheRealClock(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		t.Run(fmt.Sprintf("recovers %t", recovers), func(t *testing.T) {
			logs := captureJSONLogs(t)
			started := time.Now()
			store := &flakyCheckStore{outcomeStore: &outcomeStore{leaseTestStore: leaseStore(0)}}
			lease := 2 * time.Second
			if recovers {
				lease = time.Minute
				store.refused.Store(2)
			}
			runAttempt(t, store, Options{MaxAttempts: 5, Lease: lease, JobTimeout: time.Hour}, logJob(1), func(context.Context) error {
				return domain.Permanent(errProviderRefused)
			})
			_, failed, _ := store.snapshot()
			if recovers {
				require.Len(t, failed, 1)
				require.Contains(t, failed[0], errProviderRefused.Error())
				require.GreaterOrEqual(t, time.Since(started), 3*firstCheckWait, "two waits, the second twice as long")
				requireRepeatLines(t, logs(), "owned")
				return
			}
			require.Empty(t, failed)
			require.GreaterOrEqual(t, time.Since(started), lease-lease/100)
			requireRepeatLines(t, logs(), "lease ended")
		})
	}
}

// flakyCheckStore refuses the first renewals and checks. Zero refuses all of them.
type flakyCheckStore struct {
	*outcomeStore
	refused, calls atomic.Int32
}

func (s *flakyCheckStore) HeartbeatJob(context.Context, domain.Job, time.Duration) (bool, error) {
	if n := s.calls.Add(1); s.refused.Load() == 0 || n <= s.refused.Load() {
		return false, errDatabaseDown
	}
	return true, nil
}

func TestSevenStalledRenewalsFitIntoOneLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var limits []time.Duration
		ctx, held := holdLease(t.Context(), testLease, time.Now(), func(ctx context.Context) (bool, error) {
			deadline, _ := ctx.Deadline()
			limits = append(limits, time.Until(deadline))
			<-ctx.Done()
			return false, ctx.Err()
		}, func(context.Context, error) {})
		<-ctx.Done()
		held.drop()
		require.Len(t, limits, 7)
		for _, limit := range limits[:6] {
			require.GreaterOrEqual(t, limit, testLease/12)
		}
	})
}

// Each stalled renewal uses up one connection of the pool whose server no longer answers.
func TestStalledRenewalsReachAWorkingConnection(t *testing.T) {
	for _, stalled := range []int{1, 4, 6} {
		t.Run(fmt.Sprint(stalled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := newLeaseDatabase()
				db.renewal = stallRenewals(1, stalled)
				w := startLeaseWorker(t, db, embedChunks(db, 300, time.Second))
				time.Sleep(time.Hour)
				w.Shutdown()
				t.Logf("attempts=%d calls=%d changes=%v first renewals at %v", db.attempts, db.calls, db.changes, db.renewals[:min(8, len(db.renewals))])
				db.requireNoLateWork(t)
				require.Equal(t, 1, db.attempts)
				require.Equal(t, 300, db.calls)
				require.Equal(t, []string{"completed"}, db.changes)
			})
		})
	}
}
