package testutil

import (
	"math"
	"runtime"
	"time"
)

// clockTimeLimit is how many times as long four times the input must stay below in
// clock time.
const clockTimeLimit = 12

// clockRounds is how many times a clock time is measured before the check gives up.
const clockRounds = 12

// GrowsLinearly reports whether run takes less than twelve times as long for four times
// the input, with the shortest time of each. Reading the input once takes four to six
// times as long, and reading it again for each element about sixteen times. A limit in
// seconds would depend on the machine. Other work on the machine can only make a time
// longer, so more rounds follow when the first ones do not show it.
func GrowsLinearly(size int, run func(size int)) (linear bool, short, long time.Duration) {
	shortest := stopwatchOf(run, func() func() time.Duration {
		start := time.Now()
		return func() time.Duration { return time.Since(start) }
	})
	run(size) // the first run is slower
	short, long = math.MaxInt64, math.MaxInt64
	for round := range clockRounds {
		short, long = shortest(size, short), shortest(4*size, long)
		if round > 0 && long < clockTimeLimit*short {
			return true, short, long
		}
	}
	return false, short, long
}

// GrowsLinearlyInCPUTime is GrowsLinearly for work that run does on its own goroutine,
// measured in the processor time of its thread, which other processes change much less
// than the clock time. Work that run hands to other goroutines or processes does not
// count: use GrowsLinearly for it. Systems other than Linux and macOS measure clock time,
// with the limit of GrowsLinearly.
//
// Four times the input may take up to six times as long. Above that, sixteen times the
// input must take less than eight times as long as four times the input, so run must
// accept 16*size too. One step alone does not tell: the race detector clears the records
// of a small buffer in place but maps new memory for those of a large one, and on a busy
// machine these pages made linear work take ten times as long for four times the input,
// in every round. Such a cost comes once, at one size. Work that reads the input again for
// each element comes closer to sixteen times with each step. The times returned are those
// of the step that decided.
func GrowsLinearlyInCPUTime(size int, run func(size int)) (linear bool, short, long time.Duration) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	shortest := stopwatchOf(run, cpuStopwatch)
	run(size) // the first run is slower
	one, four, sixteen := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	// Each step measures the smaller input twice, because a time of it that is too long would
	// hide fast growth.
	for range cpuRounds {
		one = shortest(size, shortest(size, one))
		four = shortest(4*size, four)
		if four < firstCPUTimeLimit*one {
			return true, one, four
		}
		four = shortest(4*size, four)
		sixteen = shortest(16*size, sixteen)
		if sixteen < secondCPUTimeLimit*four {
			return true, four, sixteen
		}
	}
	return false, four, sixteen
}

// CPUTime returns the shortest of rounds runs of run, in the processor time of the thread
// that runs it, which other processes change much less than the clock time. Work that run
// hands to other goroutines or processes does not count. Systems other than Linux and
// macOS measure clock time. The first run is slower and does not count.
func CPUTime(rounds int, run func()) time.Duration {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	once := stopwatchOf(func(int) { run() }, cpuStopwatch)
	once(0, math.MaxInt64)
	shortest := time.Duration(math.MaxInt64)
	for range rounds {
		shortest = once(0, shortest)
	}
	return shortest
}

// stopwatchOf returns a function that measures run once with a stopwatch that clock
// starts, and returns the shorter of that time and best.
func stopwatchOf(run func(size int), clock func() func() time.Duration) func(size int, best time.Duration) time.Duration {
	return func(size int, best time.Duration) time.Duration {
		stop := clock()
		run(size)
		return min(best, stop())
	}
}
