package main

import (
	"slices"
	"testing"
)

// referenceRelease returns free followed by pages in reverse, the order the
// copying release produced before releaseChain existed. It never aliases its
// arguments.
func referenceRelease(free, pages []uint32) []uint32 {
	released := slices.Clone(pages)
	slices.Reverse(released)
	return slices.Concat(free, released)
}

// releaseAllocs returns the allocations of releasing one chain. AllocsPerRun calls
// the function once to warm up and once to measure, and each call consumes the
// chain it releases.
func releaseAllocs(free, freeCap, chain, chainCap int) float64 {
	stores := make([]*diagnosticStore, 2)
	chains := make([][]uint32, len(stores))
	for i := range stores {
		stores[i] = &diagnosticStore{freePages: pageSlice(1000000, free, freeCap)}
		chains[i] = pageSlice(0, chain, chainCap)
	}
	var call int
	return testing.AllocsPerRun(1, func() {
		discardChain(stores[call], chains[call])
		call++
	})
}
