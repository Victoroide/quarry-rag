package extractor

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// hold reserves one slot for the holder and expects it at once.
func hold(t *testing.T, limiter *Limiter, holder any) func() {
	t.Helper()
	start := time.Now()
	release, err := limiter.AcquireFor(t.Context(), holder)
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second)
	return release
}

// startAcquire reports the result of an acquisition that may have to wait.
func startAcquire(t *testing.T, limiter *Limiter, holder any) <-chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		release, err := limiter.AcquireFor(t.Context(), holder)
		if err == nil {
			t.Cleanup(release)
		}
		result <- err
	}()
	return result
}

func requireNoEntries(t *testing.T, limiter *Limiter) {
	t.Helper()
	require.Zero(t, limiter.used)
	require.Empty(t, limiter.held)
	require.Empty(t, limiter.waiting)
}

func TestLimiterOnlyHolderUsesEverySlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(2, 5*time.Second)
		first, second := hold(t, limiter, "first"), hold(t, limiter, "first")
		third := startAcquire(t, limiter, "first")
		synctest.Wait()
		require.Empty(t, third)
		second()
		require.NoError(t, <-third, "whichever slot becomes free is used")
		require.Equal(t, 2, limiter.held["first"])
		_, err := limiter.AcquireFor(t.Context(), "first")
		require.ErrorIs(t, err, ErrBusy)
		first()
	})
}

func TestLimiterShareAppliesFromTheSecondHolder(t *testing.T) {
	for _, tc := range []struct{ slots, share int }{{0, 1}, {1, 1}, {2, 1}, {3, 2}, {4, 3}} {
		limiter := NewLimiter(tc.slots, 0)
		hold(t, limiter, "second")()
		var releases []func()
		for held := range tc.share {
			release, err := limiter.AcquireFor(t.Context(), "first")
			require.NoError(t, err, "slots=%d held=%d", tc.slots, held)
			releases = append(releases, release)
		}
		_, err := limiter.AcquireFor(t.Context(), "first")
		require.ErrorIs(t, err, ErrBusy, "slots=%d", tc.slots)
		if tc.slots > 1 {
			releases = append(releases, hold(t, limiter, "second"))
		}
		_, err = limiter.AcquireFor(t.Context(), "third")
		require.ErrorIs(t, err, ErrBusy, "every slot is taken: slots=%d", tc.slots)
		for _, release := range releases {
			release()
			release()
		}
		requireNoEntries(t, limiter)
	}
}

// A holder with every slot keeps them when a second one asks, and gets no
// further slot until it is below its share.
func TestLimiterShareCountsEarlierSlots(t *testing.T) {
	limiter := NewLimiter(2, 0)
	first, second := hold(t, limiter, "first"), hold(t, limiter, "first")
	_, err := limiter.AcquireFor(t.Context(), "second")
	require.ErrorIs(t, err, ErrBusy)
	first()
	_, err = limiter.AcquireFor(t.Context(), "first")
	require.ErrorIs(t, err, ErrBusy, "one slot is still in use")
	hold(t, limiter, "second")()
	second()
	hold(t, limiter, "first")()
	requireNoEntries(t, limiter)
}

func TestLimiterPassesOverAHolderAtItsShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(2, 5*time.Second)
		second := hold(t, limiter, "second")
		first := hold(t, limiter, "first")
		again := startAcquire(t, limiter, "first")
		synctest.Wait()
		third := startAcquire(t, limiter, "third")
		synctest.Wait()

		second()
		require.NoError(t, <-third, "the earlier acquisition is at its share")
		require.Empty(t, again)
		first()
		require.NoError(t, <-again)
	})
}

func TestLimiterOffersASlotToAnotherHolderFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(2, 5*time.Second)
		hold(t, limiter, "second")
		first := hold(t, limiter, "first")
		again := startAcquire(t, limiter, "first")
		synctest.Wait()
		third := startAcquire(t, limiter, "third")
		synctest.Wait()
		first()
		require.NoError(t, <-third)
		require.ErrorIs(t, <-again, ErrBusy)
	})
}

func TestLimiterServesHoldersInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(1, 5*time.Second)
		release := hold(t, limiter, "first")
		second := startAcquire(t, limiter, "second")
		synctest.Wait()
		third := startAcquire(t, limiter, "third")
		synctest.Wait()
		release()
		require.NoError(t, <-second)
		require.ErrorIs(t, <-third, ErrBusy)
	})
}

func TestLimiterRefusedAcquisitionLeavesNoEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(2, 5*time.Second)
		held := []func(){hold(t, limiter, "first"), hold(t, limiter, "second")}
		for _, holder := range []any{"first", "third", nil} {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			start := time.Now()
			_, err := limiter.AcquireFor(ctx, holder)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, time.Second, time.Since(start))

			start = time.Now()
			_, err = limiter.AcquireFor(t.Context(), holder)
			require.ErrorIs(t, err, ErrBusy)
			require.Equal(t, 5*time.Second, time.Since(start))
		}
		require.Empty(t, limiter.waiting)
		for _, release := range held {
			release()
		}
		requireNoEntries(t, limiter)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := limiter.AcquireFor(ctx, "first")
		require.ErrorIs(t, err, context.Canceled)
		requireNoEntries(t, limiter)
	})
}

// An acquisition can get its slot at the moment it gives up.
func TestLimiterAbandonedSlotGoesToTheNext(t *testing.T) {
	limiter := NewLimiter(1, 0)
	late := &waiter{holder: "first", ready: make(chan struct{})}
	limiter.join(late)
	require.Equal(t, 1, limiter.used)
	limiter.abandon(late)
	hold(t, limiter, "second")()
	requireNoEntries(t, limiter)
}

func TestLimiterWithoutHolderUsesEverySlot(t *testing.T) {
	limiter := NewLimiter(2, 0)
	hold(t, limiter, "first")()
	for range 2 {
		release, err := limiter.Acquire(t.Context())
		require.NoError(t, err)
		t.Cleanup(release)
	}
	_, err := limiter.Acquire(t.Context())
	require.ErrorIs(t, err, ErrBusy)
	require.Empty(t, limiter.held)
	require.False(t, limiter.several, "it is not a second holder")
}
