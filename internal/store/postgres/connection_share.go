package postgres

import "context"

// connectionShare limits how many pooled connections one kind of slow work holds
// at once, so that short requests find a free one. Work that waits for its turn
// must not hold a connection. A nil share has no limit.
type connectionShare chan struct{}

// newConnectionShare allows one connection of every part in the pool, and never
// less than one.
func newConnectionShare(poolMax, part int32) connectionShare {
	return make(connectionShare, max(1, poolMax/part))
}

// tryTake takes a place if one is free.
func (s connectionShare) tryTake() bool {
	if s == nil {
		return true
	}
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

// take waits for a place until ctx ends.
func (s connectionShare) take(ctx context.Context) error {
	if s == nil {
		return nil
	}
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s connectionShare) giveBack() {
	if s != nil {
		<-s
	}
}
