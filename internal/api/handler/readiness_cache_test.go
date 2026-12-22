package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func probeCode(t *testing.T, h http.HandlerFunc) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	return rec.Code
}

func TestReadinessForgetsAFailureSooner(t *testing.T) {
	for _, tc := range []struct{ ttl, failure time.Duration }{
		{10 * time.Second, time.Second},
		{200 * time.Millisecond, 200 * time.Millisecond},
	} {
		t.Run(tc.ttl.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var down atomic.Bool
				down.Store(true)
				vectors := &healthVectorStore{}
				store := &healthChunkStore{check: func(context.Context) error {
					if down.Load() {
						return errors.New("down")
					}
					return nil
				}}
				probes := NewProbes(vectors, store, nil, tc.ttl)
				ready, health := ReadinessHandler(probes), HealthHandler(probes)

				require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
				down.Store(false)
				time.Sleep(tc.failure - time.Millisecond)
				require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
				require.EqualValues(t, 1, store.calls.Load(), "a fresh failure is reused")
				time.Sleep(time.Millisecond)
				require.Equal(t, http.StatusOK, probeCode(t, ready))
				require.EqualValues(t, 2, store.calls.Load())
				if tc.failure == tc.ttl {
					return
				}
				require.EqualValues(t, 1, vectors.calls.Load(), "only PostgreSQL is asked again")
				require.Equal(t, http.StatusServiceUnavailable, probeCode(t, health), "diagnostics keep their snapshot")

				down.Store(true)
				time.Sleep(tc.ttl - time.Millisecond)
				require.Equal(t, http.StatusOK, probeCode(t, ready), "a good result keeps the whole lifetime")
				require.EqualValues(t, 2, store.calls.Load())
				time.Sleep(time.Millisecond)
				require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
			})
		})
	}
}

func TestReadinessPrefersANewerDiagnosticFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		down.Store(true)
		store := &healthChunkStore{check: func(context.Context) error {
			if down.Load() {
				return errors.New("down")
			}
			return nil
		}}
		probes := NewProbes(&healthVectorStore{}, store, nil, 10*time.Second)
		ready, health := ReadinessHandler(probes), HealthHandler(probes)
		require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
		down.Store(false)
		time.Sleep(5 * time.Second)
		require.Equal(t, http.StatusOK, probeCode(t, ready))
		down.Store(true)
		time.Sleep(6 * time.Second)
		require.Equal(t, http.StatusServiceUnavailable, probeCode(t, health))
		require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
	})
}

func TestReadinessSharesOneCheckDuringAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var running, most atomic.Int32
		vectors := &healthVectorStore{}
		store := &healthChunkStore{check: func(ctx context.Context) error {
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			<-ctx.Done()
			return ctx.Err()
		}}
		ready := ReadinessHandler(NewProbes(vectors, store, nil, 10*time.Second))
		var callers sync.WaitGroup
		for range 60 { // one minute, 50 probes each second
			for range 50 {
				callers.Go(func() {
					if code := probeCode(t, ready); code != http.StatusServiceUnavailable {
						t.Errorf("readiness status = %d", code)
					}
				})
			}
			time.Sleep(time.Second)
		}
		callers.Wait()
		require.EqualValues(t, 1, most.Load(), "checks at the same time")
		require.LessOrEqual(t, store.calls.Load(), int32(11), "each check takes 5 seconds and is kept for 1")
		require.LessOrEqual(t, vectors.calls.Load(), int32(6), "the vector store keeps its interval")
	})
}

type readyModeStore struct {
	healthChunkStore
	reads atomic.Int32
	mode  func(context.Context) (string, error)
}

func (s *readyModeStore) CorpusAuthzMode(ctx context.Context) (string, error) {
	s.reads.Add(1)
	return s.mode(ctx)
}

func TestReadinessForgetsAFailedModeReadSooner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		down.Store(true)
		store := &readyModeStore{mode: func(context.Context) (string, error) {
			if down.Load() {
				return "", errors.New("down")
			}
			return "service", nil
		}}
		probes := NewProbes(&healthVectorStore{}, store, nil, 10*time.Second)
		probes.SetAuthzChecks("service", nil)
		ready := ReadinessHandler(probes)
		require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
		require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
		require.EqualValues(t, 1, store.reads.Load())
		down.Store(false)
		time.Sleep(time.Second)
		require.Equal(t, http.StatusOK, probeCode(t, ready))
		time.Sleep(8 * time.Second)
		require.Equal(t, http.StatusOK, probeCode(t, ready))
		require.EqualValues(t, 2, store.reads.Load(), "a good result keeps the whole lifetime")
	})
}

func TestReadinessKeepsAGoodResultWhileTheSnapshotStillFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		down.Store(true)
		store := &healthChunkStore{check: func(context.Context) error {
			if down.Load() {
				return errors.New("down")
			}
			return nil
		}}
		ready := ReadinessHandler(NewProbes(&healthVectorStore{}, store, nil, 10*time.Second))
		require.Equal(t, http.StatusServiceUnavailable, probeCode(t, ready))
		down.Store(false)
		time.Sleep(time.Second)
		for range 8 {
			require.Equal(t, http.StatusOK, probeCode(t, ready))
			time.Sleep(time.Second)
		}
		require.EqualValues(t, 2, store.calls.Load(), "a good result is not asked again")
	})
}

func TestReadinessCheckOutlivesTheCallerThatStartedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &healthChunkStore{check: func(ctx context.Context) error {
			select {
			case <-time.After(2 * time.Second):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		ready := ReadinessHandler(NewProbes(&healthVectorStore{}, store, nil, 10*time.Second))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		ready(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, http.StatusOK, probeCode(t, ready), "the next caller gets the result of the same check")
		require.EqualValues(t, 1, store.calls.Load())
	})
}

func TestReadinessLimitsTheModeRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &readyModeStore{mode: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}}
		probes := NewProbes(&healthVectorStore{}, store, nil, 10*time.Second)
		probes.SetAuthzChecks("service", nil)
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		rec := httptest.NewRecorder()
		ReadinessHandler(probes)(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, 5*time.Second, time.Since(start))
	})
}
