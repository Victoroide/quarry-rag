//go:build linux || darwin

package testutil

import (
	"time"

	"golang.org/x/sys/unix"
)

// The limits of the two steps are lower than clockTimeLimit, because processor time varies
// less. The second is halfway, as a ratio, between four and sixteen times. Processor time
// needs fewer rounds than clock time.
const (
	firstCPUTimeLimit  = 6
	secondCPUTimeLimit = 8
	cpuRounds          = 4
)

// cpuStopwatch starts a stopwatch of the processor time that the calling thread uses.
func cpuStopwatch() func() time.Duration {
	start := threadCPUTime()
	return func() time.Duration { return threadCPUTime() - start }
}

func threadCPUTime() time.Duration {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &now); err != nil {
		panic(err)
	}
	return time.Duration(now.Nano())
}
