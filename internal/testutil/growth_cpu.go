//go:build linux || darwin

package testutil

import (
	"time"

	"golang.org/x/sys/unix"
)

// cpuTimeLimit is lower than clockTimeLimit, because processor time varies less.
const cpuTimeLimit = 10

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
