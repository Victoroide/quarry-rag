package testutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var sink uint64

// busy does n steps that the compiler cannot remove.
func busy(n int) {
	x := sink
	for i := range n {
		x = x*6364136223846793005 + uint64(i)
	}
	sink = x
}

func TestGrowthMeasuresTellLinearFromFasterGrowth(t *testing.T) {
	for name, measure := range map[string]func(int, func(int)) (bool, time.Duration, time.Duration){
		"clock time":     GrowsLinearly,
		"processor time": GrowsLinearlyInCPUTime,
	} {
		t.Run(name, func(t *testing.T) {
			linear, short, long := measure(1<<18, busy)
			require.True(t, linear, "%v, and %v for four times the work", short, long)
			// Work that grows with the cube of the input.
			linear, short, long = measure(1<<9, func(n int) {
				for range n / 16 {
					for range n / 16 {
						busy(n)
					}
				}
			})
			require.False(t, linear, "%v, and %v for four times the work", short, long)
		})
	}
}
