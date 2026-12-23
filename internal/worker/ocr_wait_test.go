package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/stretchr/testify/require"
)

const (
	waitMessage  = "ingestion jobs wait for a worker with OCR"
	countMessage = "count ingestion jobs that wait for OCR"
)

// waitingStore answers each count with the next result and repeats the last one.
type waitingStore struct {
	*leaseTestStore
	mu      sync.Mutex
	results []func(context.Context) (int64, error)
	calls   []profileClaimCall
}

func waitingJobs(n int64) func(context.Context) (int64, error) {
	return func(context.Context) (int64, error) { return n, nil }
}

func (s *waitingStore) CountJobsWaitingForOCR(ctx context.Context, text, mixed, layout bool) (int64, error) {
	s.mu.Lock()
	result := s.results[min(len(s.calls), len(s.results)-1)]
	s.calls = append(s.calls, profileClaimCall{text: text, mixed: mixed, layout: layout})
	s.mu.Unlock()
	return result(ctx)
}

func TestWaitingJobsAreReportedAtTheStartAndAtALowRate(t *testing.T) {
	logs := captureJSONLogs(t)
	var started time.Time
	synctest.Test(t, func(t *testing.T) {
		store := &waitingStore{leaseTestStore: leaseStore(0), results: []func(context.Context) (int64, error){
			waitingJobs(3), waitingJobs(2), waitingJobs(0), waitingJobs(1), waitingJobs(0),
		}}
		w := New(store, nil, nil, Options{Workers: 4, PollInterval: time.Minute})
		started = time.Now()
		w.Start(t.Context())
		time.Sleep(7*waitingJobsInterval + time.Second)
		w.Shutdown()
		require.Len(t, store.calls, 8, "one count for each interval, whatever the number of claim loops")
		for _, call := range store.calls {
			require.Equal(t, profileClaimCall{}, call)
		}
	})
	lines := logLines(logs(), waitMessage)
	require.Len(t, lines, 3, "no line while no job waits")
	for i, want := range []struct {
		jobs  float64
		after time.Duration
	}{{3, 0}, {2, waitingJobsInterval}, {1, 3 * waitingJobsInterval}} {
		at, err := time.Parse(time.RFC3339Nano, lines[i]["time"].(string))
		require.NoError(t, err)
		require.Equal(t, want.after, at.Sub(started))
		delete(lines[i], "time")
		require.Equal(t, map[string]any{"level": "WARN", "msg": waitMessage, "jobs": want.jobs}, lines[i])
	}
	require.GreaterOrEqual(t, waitingJobsInterval, 5*time.Minute)
}

func TestOnlyAWorkerThatSkipsJobsCountsThem(t *testing.T) {
	detector := pdfTestDetector(func(context.Context, string, string, int) (ocr.PageResults, error) {
		return ocr.PageResults{}, nil
	})
	for _, tc := range []struct {
		name  string
		ocr   TextExtractor
		calls []profileClaimCall
	}{
		{name: "with OCR", ocr: &ocr.Client{}},
		{name: "page detection only", ocr: detector, calls: []profileClaimCall{{text: true, mixed: true}}},
		{name: "whole documents only", ocr: ocrFunc(func(context.Context, string) (string, error) { return "", nil }), calls: []profileClaimCall{{text: true}}},
		{name: "without OCR", calls: []profileClaimCall{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &waitingStore{leaseTestStore: leaseStore(0), results: []func(context.Context) (int64, error){waitingJobs(0)}}
				w := New(store, nil, nil, Options{OCR: tc.ocr})
				w.Start(t.Context())
				synctest.Wait()
				w.Shutdown()
				require.Equal(t, tc.calls, store.calls)
			})
		})
	}
}

func TestFailedCountOfWaitingJobsIsLoggedAndRepeated(t *testing.T) {
	for _, redact := range []bool{false, true} {
		logs := captureJSONLogs(t)
		synctest.Test(t, func(t *testing.T) {
			store := &waitingStore{leaseTestStore: leaseStore(0), results: []func(context.Context) (int64, error){
				func(context.Context) (int64, error) { return 0, errors.New(logProvider) }, waitingJobs(4),
			}}
			w := New(store, nil, nil, Options{PollInterval: time.Minute, RedactTelemetry: redact})
			w.Start(t.Context())
			time.Sleep(waitingJobsInterval + time.Second)
			w.Shutdown()
		})
		failures := logLines(logs(), countMessage)
		require.Len(t, failures, 1)
		require.Equal(t, "WARN", failures[0]["level"])
		if redact {
			require.NotContains(t, failures[0]["error"], logProvider)
		} else {
			require.Equal(t, logProvider, failures[0]["error"])
		}
		require.Len(t, logLines(logs(), waitMessage), 1)
	}
}

func TestStalledCountOfWaitingJobsEnds(t *testing.T) {
	logs := captureJSONLogs(t)
	synctest.Test(t, func(t *testing.T) {
		store := &waitingStore{leaseTestStore: leaseStore(0), results: []func(context.Context) (int64, error){
			func(ctx context.Context) (int64, error) { <-ctx.Done(); return 0, ctx.Err() },
		}}
		w := New(store, nil, nil, Options{})
		w.Start(t.Context())
		synctest.Wait()
		started := time.Now()
		w.Shutdown()
		require.Equal(t, stateTimeout, time.Since(started))

		canceled, cancel := context.WithCancel(t.Context())
		w = New(store, nil, nil, Options{})
		w.Start(canceled)
		synctest.Wait()
		started = time.Now()
		cancel()
		w.Shutdown()
		require.Zero(t, time.Since(started))
	})
	require.Len(t, logLines(logs(), countMessage), 1, "a count that its worker canceled did not fail")
}
