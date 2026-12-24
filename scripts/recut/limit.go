package main

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
)

// maxIndexRequests is the most requests that a run sends to the index at once.
const maxIndexRequests = 8

// requestLimit lets a number of requests run at once, and half of them after the
// index has refused one for its rate.
type requestLimit struct {
	free chan struct{}

	mu      sync.Mutex
	lowered bool
	// retired counts the running requests whose place is not used again.
	retired int
}

func newRequestLimit(requests int) *requestLimit {
	l := &requestLimit{free: make(chan struct{}, requests)}
	for range requests {
		l.free <- struct{}{}
	}
	return l
}

func (l *requestLimit) acquire(ctx context.Context) error {
	select {
	case <-l.free:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *requestLimit) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.retired > 0 {
		l.retired--
		return
	}
	l.free <- struct{}{}
}

// lower halves the limit for the rest of the run. Only the first call has an effect.
func (l *requestLimit) lower() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lowered {
		return
	}
	l.lowered = true
	for range cap(l.free) / 2 {
		select {
		case <-l.free:
		default:
			l.retired++
		}
	}
}

// indexRequests sends requests within the limit and repeats those that failed in passing.
type indexRequests struct {
	limit    *requestLimit
	attempts int
}

func (r indexRequests) send(ctx context.Context, call func(context.Context) error) error {
	return r.repeat(ctx, pcstore.Retryable, func() error {
		if err := r.limit.acquire(ctx); err != nil {
			return err
		}
		defer r.limit.release()
		err := call(ctx)
		r.noteThrottle(err)
		return err
	})
}

func (r indexRequests) noteThrottle(err error) {
	if pcstore.Throttled(err) {
		r.limit.lower()
	}
}

// repeat calls again, after a growing wait, while the error can pass.
func (r indexRequests) repeat(ctx context.Context, passing func(error) bool, call func() error) error {
	backoff := 200 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err := call()
		if err == nil || attempt >= r.attempts || ctx.Err() != nil || !passing(err) {
			return err
		}
		if waitErr := pause(ctx, backoff/2+time.Duration(rand.Int64N(int64(backoff)))); waitErr != nil { // #nosec G404 -- Retry jitter does not require cryptographic randomness.
			return err
		}
		backoff = min(5*time.Second, 2*backoff)
	}
}

func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
