package metrics

import (
	"context"
	"sync"
	"time"
)

// refreshWait is how long a scrape waits for a refresh. A slow source then
// delays every scrape of one refresh by this time in total, and not at all later.
const refreshWait = time.Second

// CachedGauge shares a refresh across concurrent scrapes and retains the last
// successful value on error. A scrape does not wait for a slow refresh: it gets
// the last value, and the refresh ends on its own. Before the first success the
// value is the zero value of T.
func CachedGauge[T any](ttl time.Duration, read func() (T, error)) func() T {
	return cachedGauge(ttl, read, time.Now)
}

func cachedGauge[T any](ttl time.Duration, read func() (T, error), now func() time.Time) func() T {
	var mu sync.Mutex
	var expires time.Time
	var value T
	// refresh ends when the running refresh does or when the wait for it is over.
	// It is nil while no refresh runs.
	var refresh context.Context
	start := func() context.Context {
		ctx, end := context.WithTimeout(context.Background(), refreshWait)
		go func() {
			next, err := read()
			mu.Lock()
			if err == nil {
				value = next
			}
			expires, refresh = now().Add(ttl), nil
			mu.Unlock()
			end()
		}()
		return ctx
	}
	return func() T {
		mu.Lock()
		if refresh == nil && !now().Before(expires) {
			refresh = start()
		}
		running := refresh
		mu.Unlock()
		if running != nil {
			<-running.Done()
		}
		mu.Lock()
		defer mu.Unlock()
		return value
	}
}
