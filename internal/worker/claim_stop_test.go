package worker

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// stoppedClaimStore gives out a document before its claim returns, as PostgreSQL does between a commit and its answer. A
// claim that is cut in between does not learn of the document.
type stoppedClaimStore struct {
	*leaseTestStore
	given  chan struct{}
	takes  time.Duration
	scoped atomic.Int32
}

func (s *stoppedClaimStore) ClaimJobInScope(ctx context.Context, owner string, lease time.Duration, maxAttempts int, _ string, _, _, _ bool, _ domain.ClaimScope) (*domain.Job, error) {
	s.scoped.Add(1)
	return s.ClaimJob(ctx, owner, lease, maxAttempts)
}

func (s *stoppedClaimStore) ClaimJob(ctx context.Context, owner string, lease time.Duration, maxAttempts int) (*domain.Job, error) {
	job, err := s.leaseTestStore.ClaimJob(ctx, owner, lease, maxAttempts)
	if job != nil {
		s.given <- struct{}{}
	}
	answer := time.NewTimer(s.takes)
	defer answer.Stop()
	select {
	case <-answer.C:
		return job, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestStopDuringClaims(t *testing.T) {
	for name, tc := range map[string]struct {
		takes, want time.Duration
		released    int
		scoped      int32
		ocr         TextExtractor // With one, a single place for scans.
	}{
		"the documents are given back":          {takes: time.Second, want: time.Second, released: 3},
		"all claims share one time limit":       {takes: time.Hour, want: stateTimeout},
		"the claims while a server is away too": {takes: time.Second, want: time.Second, released: 3, scoped: 3},
		"the claims with a place for scans too": {takes: time.Second, want: time.Second, released: 3, scoped: 3, ocr: &reader{}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &stoppedClaimStore{leaseTestStore: leaseStore(3), given: make(chan struct{}, 3), takes: tc.takes}
				w := New(store, nil, nil, Options{Workers: 3, MaxAttempts: 5, Lease: time.Minute, JobTimeout: time.Minute, PollInterval: time.Minute, Owner: "test", OCR: tc.ocr, OCRConcurrency: 1})
				if tc.scoped > 0 && tc.ocr == nil {
					w.embedding.paused, w.embedding.next = true, time.Now().Add(time.Hour)
				}
				w.Start(t.Context())
				for range 3 {
					<-store.given
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				began := time.Now()
				require.ErrorIs(t, w.ShutdownContext(ctx), context.Canceled)
				require.Equal(t, tc.want, time.Since(began))
				require.Equal(t, tc.scoped, store.scoped.Load())
				require.Len(t, store.events, tc.released)
				for range tc.released {
					require.Equal(t, "released", <-store.events)
				}
			})
		})
	}
}

// lostJobStore refuses to give a document back, as PostgreSQL does after its lease ended.
type lostJobStore struct{ *stoppedClaimStore }

func (*lostJobStore) ReleaseJob(context.Context, domain.Job) error { return domain.ErrJobNotOwned }

func TestStopDuringAClaimNamesNoDocumentOfATenant(t *testing.T) {
	logs := captureTelemetryLogs(t)
	synctest.Test(t, func(t *testing.T) {
		store := &lostJobStore{&stoppedClaimStore{leaseTestStore: leaseStore(1), given: make(chan struct{}, 1), takes: time.Second}}
		store.jobs[0].Document.ID, store.jobs[0].Tenant = "private-document", "tenant"
		w := New(store, nil, nil, Options{Workers: 1, MaxAttempts: 5, Lease: time.Minute, JobTimeout: time.Minute, PollInterval: time.Minute, Owner: "test"})
		w.Start(t.Context())
		<-store.given
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, w.ShutdownContext(ctx), context.Canceled)
	})
	require.Len(t, claimLogLines(logs, "update ingestion state"), 1)
	require.NotContains(t, logs.String(), "private-document")
}
