//go:build !linux && !darwin

package testutil

import "time"

const cpuTimeLimit = clockTimeLimit

// cpuStopwatch measures the clock time where the system does not tell the processor
// time of a thread.
func cpuStopwatch() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}
