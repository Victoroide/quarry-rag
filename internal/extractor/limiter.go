package extractor

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// ErrBusy indicates that no upload slot became available before the queue timeout.
var ErrBusy = errors.New("extractor: too many concurrent uploads")

// Limiter bounds concurrent uploads, including the time spent reading their
// bodies. Once a second holder has asked for a slot, it also bounds the share of
// the slots that one holder can use.
type Limiter struct {
	size, share int
	wait        time.Duration

	mu      sync.Mutex
	used    int
	held    map[any]int // slots of each holder that has one
	waiting []*waiter   // in order of arrival
	first   any         // the only holder so far
	several bool        // a second holder has asked for a slot
}

// waiter is one acquisition. ready is closed when it has its slot.
type waiter struct {
	holder any
	ready  chan struct{}
}

// NewLimiter creates a limiter with n slots and a maximum queue wait. The share
// of one holder is one slot less than n, and at least one.
func NewLimiter(n int, wait time.Duration) *Limiter {
	n = max(n, 1)
	return &Limiter{size: n, share: max(n-1, 1), wait: wait, held: make(map[any]int)}
}

// Acquire reserves a slot without a holder, which no share applies to, and
// returns an idempotent release function.
func (l *Limiter) Acquire(ctx context.Context) (func(), error) {
	return l.AcquireFor(ctx, nil)
}

// AcquireFor reserves a slot within the holder's share and returns an idempotent
// release function. The holder must be comparable. Slots go to the waiting
// acquisitions in order of arrival. Those of a holder at its share are passed
// over, and a released slot is first offered to the other holders.
func (l *Limiter) AcquireFor(ctx context.Context, holder any) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &waiter{holder: holder, ready: make(chan struct{})}
	l.join(w)
	if err := l.await(ctx, w); err != nil {
		l.abandon(w)
		return nil, err
	}
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.release(holder)
	}), nil
}

func (l *Limiter) join(w *waiter) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.holder != nil {
		if l.first == nil {
			l.first = w.holder
		}
		l.several = l.several || l.first != w.holder
	}
	// Every upload that already waits is held back by the slots or by its share, so
	// only the new one can get a slot now.
	if !l.grant(w) {
		l.waiting = append(l.waiting, w)
	}
}

func (l *Limiter) await(ctx context.Context, w *waiter) error {
	select {
	case <-w.ready:
		return nil
	default:
	}
	if l.wait <= 0 {
		return ErrBusy
	}
	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ErrBusy
	}
}

// abandon takes an acquisition out of the queue, or gives its slot back when it
// got one at the last moment.
func (l *Limiter) abandon(w *waiter) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(l.waiting, w); i >= 0 {
		l.waiting = slices.Delete(l.waiting, i, i+1)
		return
	}
	l.release(w.holder)
}

// release frees one slot of the holder. The caller holds mu.
func (l *Limiter) release(holder any) {
	l.used--
	if holder != nil {
		l.held[holder]--
		if l.held[holder] == 0 {
			delete(l.held, holder)
		}
	}
	// The released slot is offered to the other holders first.
	for _, own := range []bool{false, true} {
		l.waiting = slices.DeleteFunc(l.waiting, func(w *waiter) bool {
			return (w.holder == holder) == own && l.grant(w)
		})
	}
}

// grant gives the acquisition a slot when one is free and its holder is below
// its share. The caller holds mu.
func (l *Limiter) grant(w *waiter) bool {
	if l.used == l.size || w.holder != nil && l.several && l.held[w.holder] >= l.share {
		return false
	}
	l.used++
	if w.holder != nil {
		l.held[w.holder]++
	}
	close(w.ready)
	return true
}
