package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	logDocumentID = "7a6f1c52-3b0e-4d8a-9c41-0e5f6b7a8c9d"
	logFileName   = "quarterly-board-minutes.pdf"
	logProvider   = "provider says: key sk-live-4242 rejected for tenant acme"
	logContent    = "classified paragraph about the merger"
)

// outcomeStore records the reason and the result of every state change it applies.
type outcomeStore struct {
	*leaseTestStore
	mu  sync.Mutex
	err error
	// lost and hbErr are what every lease renewal and ownership check returns.
	lost     bool
	hbErr    error
	retried  []string
	failed   []string
	released int
}

func (s *outcomeStore) HeartbeatJob(context.Context, domain.Job, time.Duration) (bool, error) {
	return !s.lost && s.hbErr == nil, s.hbErr
}

func (*outcomeStore) PostponeJob(context.Context, domain.Job, time.Duration, string) error {
	return nil
}

func (s *outcomeStore) RetryJob(_ context.Context, _ domain.Job, _ time.Duration, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.retried = append(s.retried, reason)
	return nil
}

func (s *outcomeStore) FailJob(_ context.Context, _ domain.Job, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.failed = append(s.failed, reason)
	return nil
}

func (s *outcomeStore) ReleaseJob(context.Context, domain.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.released++
	return nil
}

func (s *outcomeStore) snapshot() (retried, failed []string, released int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.retried...), append([]string(nil), s.failed...), s.released
}

// captureJSONLogs makes a JSON logger the default and returns what it writes.
func captureJSONLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	return func() []map[string]any {
		var records []map[string]any
		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			var record map[string]any
			if line != "" && json.Unmarshal([]byte(line), &record) == nil {
				records = append(records, record)
			}
		}
		return records
	}
}

// attemptLines returns the lines that report how an attempt ended, whatever their message.
func attemptLines(records []map[string]any) []map[string]any {
	var lines []map[string]any
	for _, record := range records {
		if msg, _ := record["msg"].(string); msg == "ingestion attempt failed, retry scheduled" || msg == "ingestion failed" {
			lines = append(lines, record)
		}
	}
	return lines
}

func runAttempt(t *testing.T, store domain.JobStore, opts Options, job domain.Job, run func(context.Context) error) {
	t.Helper()
	w := New(store, []pipeline.Stage{leaseTestStage{run}}, nil, opts)
	w.process(t.Context(), job)
}

func logJob(attempts int) domain.Job {
	name := logFileName
	return domain.Job{
		Document: domain.Document{ID: logDocumentID, FileName: &name, Content: logContent},
		Attempts: attempts,
	}
}

func TestEveryRetryAndFailureWritesOneLineWithItsCause(t *testing.T) {
	tests := []struct {
		name      string
		attempts  int
		stageErr  error
		wantLevel string
		wantMsg   string
		retried   bool
	}{
		{name: "retry", attempts: 2, stageErr: errors.New("embed_stage: chunk c3: connection reset"), wantLevel: "WARN", wantMsg: "ingestion attempt failed, retry scheduled", retried: true},
		{name: "attempts exhausted", attempts: 5, stageErr: errors.New("embed_stage: chunk c3: connection reset"), wantLevel: "ERROR", wantMsg: "ingestion failed"},
		{name: "permanent", attempts: 1, stageErr: domain.Permanent(errors.New("embed_stage: input refused")), wantLevel: "ERROR", wantMsg: "ingestion failed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			m := metrics.NewService(nil)
			store := &outcomeStore{leaseTestStore: leaseStore(0)}
			runAttempt(t, store, Options{MaxAttempts: 5, Lease: time.Hour, JobTimeout: time.Hour, Metrics: m}, logJob(tc.attempts),
				func(context.Context) error { return tc.stageErr })

			lines := attemptLines(logs())
			require.Len(t, lines, 1, "one line for the one outcome")
			line := lines[0]
			require.Equal(t, tc.wantLevel, line["level"])
			require.Equal(t, tc.wantMsg, line["msg"])
			require.Equal(t, logDocumentID, line["document_id"])
			require.EqualValues(t, tc.attempts, line["attempt"])
			require.EqualValues(t, 5, line["max_attempts"])
			require.Contains(t, line["error"], tc.stageErr.Error())
			if tc.retried {
				require.Contains(t, line, "delay_ms")
				require.NotContains(t, line, "provider_wait_ms")
			} else {
				require.NotContains(t, line, "delay_ms")
			}

			var counted strings.Builder
			require.NoError(t, m.Registry.WriteText(&counted))
			result := map[bool]string{true: "retried", false: "failed"}[tc.retried]
			require.Contains(t, counted.String(), `quarry_ingest_jobs_total{result="`+result+`"} 1`)
		})
	}
}

func TestAttemptLinesNameNoIdentifierOrProviderTextWhenRedacted(t *testing.T) {
	leaky := fmt.Errorf("embed_stage: document %s file %s: %s: %s", logDocumentID, logFileName, logProvider, logContent)
	tests := []struct {
		name     string
		opts     Options
		tenant   string
		attempts int
		stageErr error
		wantMsg  string
		wantErr  string
	}{
		{name: "retry in grants mode", opts: Options{RedactTelemetry: true}, attempts: 2, stageErr: leaky, wantMsg: "ingestion attempt failed, retry scheduled", wantErr: "operation failed"},
		{name: "failure in grants mode", opts: Options{RedactTelemetry: true}, attempts: 5, stageErr: leaky, wantMsg: "ingestion failed", wantErr: "operation failed"},
		{name: "permanent failure in grants mode", opts: Options{RedactTelemetry: true}, attempts: 1, stageErr: domain.Permanent(leaky), wantMsg: "ingestion failed", wantErr: "operation failed"},
		{name: "owned job", tenant: "tenant-a", attempts: 2, stageErr: leaky, wantMsg: "ingestion attempt failed, retry scheduled", wantErr: "operation failed"},
		{name: "throttled retry", opts: Options{RedactTelemetry: true}, attempts: 2, stageErr: fmt.Errorf("%w: %w", domain.UpstreamThrottled(time.Minute), leaky), wantMsg: "ingestion attempt failed, retry scheduled", wantErr: "operation failed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var raw bytes.Buffer
			testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&raw, &slog.HandlerOptions{Level: slog.LevelDebug}))))
			store := &outcomeStore{leaseTestStore: leaseStore(0)}
			opts := tc.opts
			opts.MaxAttempts, opts.Lease, opts.JobTimeout = 5, time.Hour, time.Hour
			job := logJob(tc.attempts)
			job.Tenant = tc.tenant
			runAttempt(t, store, opts, job, func(context.Context) error { return tc.stageErr })

			var records []map[string]any
			for line := range strings.SplitSeq(strings.TrimSpace(raw.String()), "\n") {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &record))
				records = append(records, record)
			}
			lines := attemptLines(records)
			require.Len(t, lines, 1, "the line is still written")
			require.Equal(t, tc.wantMsg, lines[0]["msg"])
			require.Equal(t, tc.wantErr, lines[0]["error"])
			require.EqualValues(t, tc.attempts, lines[0]["attempt"])
			require.NotContains(t, lines[0], "document_id")
			for _, secret := range []string{logDocumentID, logFileName, "sk-live-4242", "acme", logContent, "provider says", "embed_stage"} {
				require.NotContains(t, raw.String(), secret)
			}
		})
	}
}

func TestOutcomesThatAreNotRetriesOrFailuresAddNoLine(t *testing.T) {
	tests := []struct {
		name  string
		store *outcomeStore
		run   func(context.CancelFunc) func(context.Context) error
		job   domain.Job
		// The state changes the store applied, as retried, failed and released.
		want [3]int
	}{
		{
			name:  "shutdown releases the job",
			store: &outcomeStore{leaseTestStore: leaseStore(0)},
			run: func(cancel context.CancelFunc) func(context.Context) error {
				return func(context.Context) error { cancel(); return context.Canceled }
			},
			job:  logJob(1),
			want: [3]int{0, 0, 1},
		},
		{
			name:  "the lease is gone",
			store: &outcomeStore{leaseTestStore: leaseStore(0)},
			run: func(context.CancelFunc) func(context.Context) error {
				return func(context.Context) error { return domain.ErrJobNotOwned }
			},
			job:  logJob(1),
			want: [3]int{},
		},
		{
			name:  "the state change is rejected",
			store: &outcomeStore{leaseTestStore: leaseStore(0), err: domain.ErrJobNotOwned},
			run: func(context.CancelFunc) func(context.Context) error {
				return func(context.Context) error { return errors.New("temporary") }
			},
			job:  logJob(1),
			want: [3]int{},
		},
		{
			name:  "the final state change is rejected",
			store: &outcomeStore{leaseTestStore: leaseStore(0), err: domain.ErrJobNotOwned},
			run: func(context.CancelFunc) func(context.Context) error {
				return func(context.Context) error { return errors.New("temporary") }
			},
			job:  logJob(5),
			want: [3]int{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := New(tc.store, []pipeline.Stage{leaseTestStage{tc.run(cancel)}}, nil, Options{MaxAttempts: 5, Lease: time.Hour, JobTimeout: time.Hour})
			w.process(ctx, tc.job)
			retried, failed, released := tc.store.snapshot()
			require.Equal(t, tc.want, [3]int{len(retried), len(failed), released})
			require.Empty(t, attemptLines(logs()), "no retry or failure was recorded, so none is logged")
		})
	}
}

func TestReasonNamesTheJobTimeoutOnlyWhenItEndedTheAttempt(t *testing.T) {
	// A stage that waits for the limit needs one that leaves room for the steps before it. The other
	// stages return at once, so their limit can be long.
	const waited, unwaited = 250 * time.Millisecond, time.Minute
	prefix := "ingestion did not finish within INGEST_JOB_TIMEOUT (" + waited.String() + ")"
	untilDeadline := func(wrap func(error) error) func(context.Context) error {
		return func(ctx context.Context) error { <-ctx.Done(); return wrap(ctx.Err()) }
	}
	tests := []struct {
		name       string
		attempts   int
		run        func(context.Context) error
		wantPrefix bool
		want       string
		// waits is set for a stage that returns only when the limit has passed.
		waits bool
	}{
		{name: "embedding stage", attempts: 1, run: untilDeadline(func(err error) error { return fmt.Errorf("embed_stage: chunk c450: %w", err) }), wantPrefix: true, want: "embed_stage: chunk c450: context deadline exceeded", waits: true},
		{name: "last attempt", attempts: 5, run: untilDeadline(func(err error) error { return fmt.Errorf("embed_stage: %w", err) }), wantPrefix: true, want: "embed_stage: context deadline exceeded", waits: true},
		{name: "error that does not unwrap to the deadline", attempts: 1, run: untilDeadline(func(error) error { return status.Error(codes.DeadlineExceeded, "rpc deadline") }), wantPrefix: true, want: "rpc deadline", waits: true},
		{name: "error before the deadline", attempts: 1, run: func(context.Context) error { return errors.New("embed_stage: connection reset") }, want: "embed_stage: connection reset"},
		{name: "provider wait that does not fit", attempts: 1, run: func(context.Context) error { return fmt.Errorf("embed_stage: %w", domain.UpstreamThrottled(time.Hour)) }, want: "embed_stage: "},
		{name: "permanent error after the deadline", attempts: 1, run: untilDeadline(func(error) error { return domain.Permanent(errors.New("invalid")) }), want: "invalid", waits: true},
		{name: "permanent error", attempts: 1, run: func(context.Context) error { return domain.Permanent(errors.New("invalid")) }, want: "invalid"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &outcomeStore{leaseTestStore: leaseStore(0)}
			limit := unwaited
			if tc.waits {
				limit = waited
			}
			runAttempt(t, store, Options{MaxAttempts: 5, Lease: time.Hour, JobTimeout: limit}, logJob(tc.attempts), tc.run)
			retried, failed, _ := store.snapshot()
			reasons := slices.Concat(retried, failed)
			require.Len(t, reasons, 1)
			if tc.wantPrefix {
				require.True(t, strings.HasPrefix(reasons[0], prefix+": "), reasons[0])
				require.True(t, strings.HasSuffix(reasons[0], tc.want), reasons[0])
				return
			}
			require.NotContains(t, reasons[0], "INGEST_JOB_TIMEOUT")
			require.Contains(t, reasons[0], tc.want)
		})
	}
}

func TestJobTimeoutLineIsAnonymousWhenRedacted(t *testing.T) {
	// The stage waits for the limit, which leaves room for the steps before the stage.
	const limit = 200 * time.Millisecond
	tests := []struct {
		name string
		wrap func(error) error
	}{
		{name: "error wrapping the deadline", wrap: func(err error) error {
			return fmt.Errorf("embed_stage: %s %s: %w", logDocumentID, logProvider, err)
		}},
		{name: "error that does not unwrap to the deadline", wrap: func(error) error {
			return status.Error(codes.DeadlineExceeded, logDocumentID+" "+logProvider)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var raw bytes.Buffer
			testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&raw, &slog.HandlerOptions{Level: slog.LevelDebug}))))
			store := &outcomeStore{leaseTestStore: leaseStore(0)}
			ran := false
			runAttempt(t, store, Options{RedactTelemetry: true, MaxAttempts: 5, Lease: time.Hour, JobTimeout: limit}, logJob(1),
				func(ctx context.Context) error {
					ran = true
					<-ctx.Done()
					return tc.wrap(ctx.Err())
				})
			require.True(t, ran, "the limit left room for the stage to start")
			var lines []map[string]any
			for l := range strings.SplitSeq(strings.TrimSpace(raw.String()), "\n") {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(l), &record))
				lines = append(lines, record)
			}
			lines = attemptLines(lines)
			require.Len(t, lines, 1)
			require.Equal(t, "operation timed out", lines[0]["error"])
			require.NotContains(t, raw.String(), logDocumentID)
			require.NotContains(t, raw.String(), "sk-live-4242")
			retried, _, _ := store.snapshot()
			require.Len(t, retried, 1)
			require.Contains(t, retried[0], "INGEST_JOB_TIMEOUT ("+limit.String()+")", "the stored reason keeps its detail")
		})
	}
}

// leakyState is the text of a database or provider error that quotes everything a log must not hold.
func leakyState() error {
	return fmt.Errorf("write job %s file %s: %s: %s", logDocumentID, logFileName, logProvider, logContent)
}

func stateUpdateLines(records []map[string]any) []map[string]any {
	var lines []map[string]any
	for _, record := range records {
		if record["msg"] == "update ingestion state" {
			lines = append(lines, record)
		}
	}
	return lines
}

func TestFailedStateUpdateNamesTheAttemptAndTheCause(t *testing.T) {
	stageErr := fmt.Errorf("embed_stage: document %s file %s: %s: %s", logDocumentID, logFileName, logProvider, logContent)
	tests := []struct {
		name      string
		attempts  int
		store     func() *outcomeStore
		run       func(context.Context) error
		timeout   time.Duration
		wantCause string
		counted   string
	}{
		{name: "retry", attempts: 2, store: func() *outcomeStore { return &outcomeStore{leaseTestStore: leaseStore(0), err: leakyState()} },
			run: func(context.Context) error { return stageErr }, wantCause: "operation failed", counted: "retried"},
		{name: "final failure", attempts: 5, store: func() *outcomeStore { return &outcomeStore{leaseTestStore: leaseStore(0), err: leakyState()} },
			run: func(context.Context) error { return stageErr }, wantCause: "operation failed", counted: "failed"},
		{name: "ownership check fails before the final failure", attempts: 5, store: func() *outcomeStore { return &outcomeStore{leaseTestStore: leaseStore(0), hbErr: leakyState()} },
			run: func(context.Context) error { return stageErr }, wantCause: "operation failed", counted: "failed"},
		{name: "retry after the job timeout", attempts: 2, store: func() *outcomeStore { return &outcomeStore{leaseTestStore: leaseStore(0), err: leakyState()} },
			timeout: 20 * time.Millisecond, run: func(ctx context.Context) error { <-ctx.Done(); return fmt.Errorf("%w: %w", ctx.Err(), stageErr) },
			wantCause: "operation timed out", counted: "retried"},
	}
	for _, redact := range []bool{false, true} {
		for _, tc := range tests {
			t.Run(map[bool]string{false: "service", true: "grants"}[redact]+"/"+tc.name, func(t *testing.T) {
				var raw bytes.Buffer
				testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&raw, &slog.HandlerOptions{Level: slog.LevelDebug}))))
				m := metrics.NewService(nil)
				store := tc.store()
				timeout := tc.timeout
				if timeout == 0 {
					timeout = time.Hour
				}
				synctest.Test(t, func(t *testing.T) {
					runAttempt(t, store, Options{RedactTelemetry: redact, MaxAttempts: 5, Lease: time.Hour, JobTimeout: timeout, Metrics: m}, logJob(tc.attempts), tc.run)
				})

				var records []map[string]any
				for line := range strings.SplitSeq(strings.TrimSpace(raw.String()), "\n") {
					var record map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &record))
					records = append(records, record)
				}
				require.Empty(t, attemptLines(records), "a transition that was not saved has no outcome line")
				lines := stateUpdateLines(records)
				require.Len(t, lines, 1)
				line := lines[0]
				require.Equal(t, "ERROR", line["level"])
				require.EqualValues(t, tc.attempts, line["attempt"])
				require.Contains(t, line, "cause")
				if redact {
					require.Equal(t, "operation failed", line["error"])
					require.Equal(t, tc.wantCause, line["cause"])
					require.NotContains(t, line, "document_id")
					for _, secret := range []string{logDocumentID, logFileName, "sk-live-4242", "acme", logContent, "provider says", "embed_stage", "write job"} {
						require.NotContains(t, raw.String(), secret)
					}
				} else {
					require.Equal(t, logDocumentID, line["document_id"])
					require.Contains(t, line["cause"], logProvider)
					require.Contains(t, line["error"], "write job")
				}

				var counted strings.Builder
				require.NoError(t, m.Registry.WriteText(&counted))
				require.NotContains(t, counted.String(), `result="`+tc.counted+`"`, "nothing is counted for a transition that was not saved")
			})
		}
	}
}

func TestReleaseFailureNamesNoCause(t *testing.T) {
	logs := captureJSONLogs(t)
	store := &outcomeStore{leaseTestStore: leaseStore(0), err: errors.New("connection refused")}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error { cancel(); return context.Canceled }}}, nil, Options{MaxAttempts: 5, Lease: time.Hour, JobTimeout: time.Hour})
	w.process(ctx, logJob(1))
	lines := stateUpdateLines(logs())
	require.Len(t, lines, 1)
	require.NotContains(t, lines[0], "cause")
	require.NotContains(t, lines[0], "attempt")
}

func TestNoOutcomeLineWhenTheLeaseIsLostOrOwnershipIsNotConfirmed(t *testing.T) {
	tests := []struct {
		name     string
		store    *outcomeStore
		lease    time.Duration
		attempts int
		run      func(context.Context) error
	}{
		{name: "renewal reports the lease lost", store: &outcomeStore{leaseTestStore: leaseStore(0), lost: true}, lease: 30 * time.Millisecond, attempts: 1,
			run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		{name: "ownership check says the lease is gone", store: &outcomeStore{leaseTestStore: leaseStore(0), lost: true}, lease: time.Hour, attempts: 5,
			run: func(context.Context) error { return errors.New("embed_stage: connection reset") }},
		{name: "ownership check fails", store: &outcomeStore{leaseTestStore: leaseStore(0), hbErr: errors.New("connection refused")}, lease: time.Hour, attempts: 5,
			run: func(context.Context) error { return errors.New("embed_stage: connection reset") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureJSONLogs(t)
			synctest.Test(t, func(t *testing.T) {
				runAttempt(t, tc.store, Options{MaxAttempts: 5, Lease: tc.lease, JobTimeout: time.Hour}, logJob(tc.attempts), tc.run)
			})
			retried, failed, released := tc.store.snapshot()
			require.Equal(t, [3]int{}, [3]int{len(retried), len(failed), released})
			require.Empty(t, attemptLines(logs()), "no transition was recorded, so no outcome line")
		})
	}
}

func TestReasonKeepsTheProviderDeadlineApartFromTheJobTimeout(t *testing.T) {
	store := &outcomeStore{leaseTestStore: leaseStore(0)}
	runAttempt(t, store, Options{MaxAttempts: 5, Lease: time.Hour, JobTimeout: time.Hour}, logJob(1),
		func(ctx context.Context) error {
			child, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
			defer cancel()
			<-child.Done()
			return fmt.Errorf("ocr: detection request: %w", child.Err())
		})
	retried, _, _ := store.snapshot()
	require.Equal(t, []string{"pipeline: stage embed failed: ocr: detection request: context deadline exceeded"}, retried, "the job still had time, so the setting is not named")
}

// slowExistenceStore takes longer to answer the compensation check than the job has left.
type slowExistenceStore struct {
	*outcomeStore
	pause time.Duration
}

func (s slowExistenceStore) DocumentExists(context.Context, domain.DocumentID) (bool, error) {
	time.Sleep(s.pause)
	return true, nil
}

func TestSlowCompensationDoesNotRelabelAnEarlierError(t *testing.T) {
	// The check outlasts the rest of the limit, and the limit leaves room for the steps before the stage.
	const limit = 250 * time.Millisecond
	store := slowExistenceStore{outcomeStore: &outcomeStore{leaseTestStore: leaseStore(0)}, pause: 2 * limit}
	w := New(store, []pipeline.Stage{leaseTestStage{func(context.Context) error {
		return fmt.Errorf("embed_stage: %w", errors.New("HTTP status 500"))
	}}}, &revisionVectorRecorder{}, Options{HostedVectorManifest: true, MaxAttempts: 5, Lease: time.Hour, JobTimeout: limit, Owner: "test"})
	job := logJob(1)
	job.Incarnation = "6f1f2b3e-0c4d-4e5f-8a9b-0c1d2e3f4a5b"
	w.process(t.Context(), job)
	retried, _, _ := store.snapshot()
	require.Equal(t, []string{"pipeline: stage embed failed: embed_stage: HTTP status 500"}, retried, "the stage failed before the deadline, whatever the cleanup took")
}
