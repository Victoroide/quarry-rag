package testutil

import (
	"math"
	"time"
)

// GrowsLinearly reports whether run takes less than twelve times as long for four times
// the input, with the shortest time of each. Reading the input once takes four to six
// times as long, and reading it again for each element about sixteen times. A limit in
// seconds would depend on the machine. Other work on the machine can only make a time
// longer, so more rounds follow when the first ones do not show it.
func GrowsLinearly(size int, run func(size int)) (linear bool, short, long time.Duration) {
	run(size) // the first run is slower
	short, long = math.MaxInt64, math.MaxInt64
	measure := func(size int, best time.Duration) time.Duration {
		start := time.Now()
		run(size)
		return min(best, time.Since(start))
	}
	for round := range 12 {
		short, long = measure(size, short), measure(4*size, long)
		if round > 0 && long < 12*short {
			return true, short, long
		}
	}
	return false, short, long
}
