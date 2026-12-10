package main

import "slices"

// referenceRelease returns free followed by pages in reverse, the order the
// copying release produced before releaseChain existed. It never aliases its
// arguments.
func referenceRelease(free, pages []uint32) []uint32 {
	released := slices.Clone(pages)
	slices.Reverse(released)
	return slices.Concat(free, released)
}
