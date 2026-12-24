package testutil

import (
	"math"
	"runtime"
	"time"
)

// clockTimeLimit is how many times as long four times the input must stay below in
// clock time.
const clockTimeLimit = 12

// GrowsLinearly reports whether run takes less than twelve times as long for four times
// the input, with the shortest time of each. Reading the input once takes four to six
// times as long, and reading it again for each element about sixteen times. A limit in
// seconds would depend on the machine. Other work on the machine can only make a time
// longer, so more rounds follow when the first ones do not show it.
func GrowsLinearly(size int, run func(size int)) (linear bool, short, long time.Duration) {
	return growsLinearly(size, clockTimeLimit, run, func() func() time.Duration {
		start := time.Now()
		return func() time.Duration { return time.Since(start) }
	})
}

// GrowsLinearlyInCPUTime is GrowsLinearly for work that run does on its own goroutine,
// measured in the processor time of its thread, with a limit of ten times. When many
// processes compete for the processors, the clock time of one run is several times as
// long, and that of a longer run is more often so; on a loaded machine one run in seven
// took twelve times as long as a run of a quarter the size. The processor time stays
// within two times the usual ratio. Work that run hands to other goroutines or
// processes does not count: use GrowsLinearly for it. Systems other than Linux and macOS
// measure clock time, with the limit of GrowsLinearly.
func GrowsLinearlyInCPUTime(size int, run func(size int)) (linear bool, short, long time.Duration) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return growsLinearly(size, cpuTimeLimit, run, cpuStopwatch)
}

// growsLinearly measures with the stopwatches that clock starts, and accepts a long run
// that takes less than limit times as long as the short one.
func growsLinearly(size, limit int, run func(size int), clock func() func() time.Duration) (linear bool, short, long time.Duration) {
	run(size) // the first run is slower
	short, long = math.MaxInt64, math.MaxInt64
	measure := func(size int, best time.Duration) time.Duration {
		stop := clock()
		run(size)
		return min(best, stop())
	}
	for round := range 12 {
		short, long = measure(size, short), measure(4*size, long)
		if round > 0 && long < time.Duration(limit)*short {
			return true, short, long
		}
	}
	return false, short, long
}
