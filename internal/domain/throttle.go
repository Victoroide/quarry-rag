package domain

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

const (
	// maxThrottleWait is the longest wait a provider can ask for. A longer one, such
	// as a daily quota, ends the attempt.
	maxThrottleWait = 2 * time.Minute
	// maxIdleWaits bounds the waits in a row in which the provider accepts nothing
	// for any document. Without Retry-After they add up to 63 seconds, which covers
	// a limit for each minute.
	maxIdleWaits = 6
)

// ThrottleWait returns how long to wait before the next embedding request after err,
// and false when err is not a throttled request or waiting cannot help: the provider
// asks for more than two minutes, idle waits in a row accepted nothing, or the wait
// would pass the deadline of ctx. Any accepted request resets idle.
func ThrottleWait(ctx context.Context, err error, idle int) (time.Duration, bool) {
	if !errors.Is(err, ErrUpstreamThrottled) || idle >= maxIdleWaits {
		return 0, false
	}
	wait := max(ThrottledWait(err), time.Second<<idle)
	if wait > maxThrottleWait {
		return 0, false
	}
	wait += time.Duration(rand.Int64N(int64(time.Second))) // #nosec G404 -- Retry jitter does not require cryptographic randomness.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return 0, false
	}
	return wait, true
}
