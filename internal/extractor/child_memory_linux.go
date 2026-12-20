//go:build !race

package extractor

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"syscall"
)

// limitChildMemory refuses the process address space beyond its current size
// plus limit bytes, so that an allocation past it ends the process. The Go
// runtime reserves heap address space before it uses it, which a limit on data
// memory alone would not count. A stricter inherited limit is kept.
func limitChildMemory(limit uint64) error {
	statm, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return err
	}
	field, _, _ := bytes.Cut(statm, []byte(" "))
	pages, err := strconv.ParseUint(string(field), 10, 64)
	if err != nil {
		return fmt.Errorf("read process size: %w", err)
	}
	pageSize := os.Getpagesize()
	if pageSize <= 0 {
		return fmt.Errorf("read page size: %d", pageSize)
	}
	size := pages*uint64(pageSize) + limit
	var current syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_AS, &current); err != nil {
		return err
	}
	return syscall.Setrlimit(syscall.RLIMIT_AS, &syscall.Rlimit{Cur: min(size, current.Cur), Max: min(size, current.Max)})
}
