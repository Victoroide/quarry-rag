//go:build linux || darwin

package testutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGrowsLinearlyInCPUTimeTellsLinearFromFasterGrowth(t *testing.T) {
	const size = 1 << 16
	for name, work := range map[string]struct {
		steps  func(n int) int
		linear bool
	}{
		"the input once": {func(n int) int { return n }, true},
		"a cost that only larger inputs have": {func(n int) int {
			if n > size {
				return 3 * n
			}
			return n
		}, true},
		"the input again for each element": {func(n int) int { return n * (4 * n / size) }, false},
		// Four times the input takes only eight times as long, and sixteen times takes
		// twelve times as long as that.
		"a part of the input again for each element": {func(n int) int { return 2*n + n*(n/size) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			linear, short, long := GrowsLinearlyInCPUTime(size, func(n int) { busy(work.steps(n)) })
			require.Equal(t, work.linear, linear, "%v, and %v for four times the input", short, long)
		})
	}
}

func TestCPUTimeCountsTheWorkAndNotTheWaiting(t *testing.T) {
	const wait = 200 * time.Millisecond
	waiting := CPUTime(3, func() { time.Sleep(wait) })
	require.Less(t, waiting, wait/10, "a wait of %v used processor time", wait)
	working := CPUTime(3, func() { busy(1 << 22) })
	require.Greater(t, working, waiting)
}
