//go:build !linux || race

package extractor

// limitChildMemory leaves the Go memory limit and the timeout as the only
// limits. Only Linux sets a hard limit, and the race detector maps its shadow
// memory later, which an address space limit refuses.
func limitChildMemory(uint64) error { return nil }
