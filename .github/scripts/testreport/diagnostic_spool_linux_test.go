package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDiagnosticSpillBrokenPipeCleansUp(t *testing.T) {
	temp := t.TempDir()
	reader, writer, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	}()
	cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestDiagnosticSpillProcess$")
	cmd.Env = append(os.Environ(), reportProcess+"=1", "TMPDIR="+temp)
	cmd.Stdin = bytes.NewBufferString(stream(t,
		event{Action: "output", Package: "a", Test: "TestA", Output: "test output\n"},
		event{Action: "pass", Package: "a", Test: "TestA"},
		event{Action: "pass", Package: "a"},
	))
	cmd.Stdout, cmd.Stderr = writer, io.Discard
	var exited *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("broken pipe exit = %v", err)
	}
	files, err := os.ReadDir(temp)
	if err != nil || len(files) != 0 {
		t.Fatalf("temporary files after broken pipe: %v, %v", files, err)
	}
}

// BenchmarkDiagnosticSpillPeakRSS measures each input in a fresh Linux
// process. The parent generates the input and the child discards the output.
// It guards the peak resident set size, which varies by about a megabyte from
// run to run, and also reports the bytes the reporter allocates, which vary far
// less and resolve a change of a few hundred kilobytes.
func BenchmarkDiagnosticSpillPeakRSS(b *testing.B) {
	const maxRSSIncreaseKiB = 32 * 1024
	var small, large reporterUsage
	for b.Loop() {
		small = diagnosticUsage(b, 16)
		large = diagnosticUsage(b, 128)
		if large.maxRSSKiB-small.maxRSSKiB > maxRSSIncreaseKiB {
			b.Fatalf("peak RSS increased by %d KiB (16 MiB stream: %d KiB, 128 MiB stream: %d KiB)",
				large.maxRSSKiB-small.maxRSSKiB, small.maxRSSKiB, large.maxRSSKiB)
		}
		verifyReusedDiagnosticVolume(b, 1536)
	}
	b.ReportMetric(float64(small.maxRSSKiB), "KiB_RSS_16MiB")
	b.ReportMetric(float64(large.maxRSSKiB), "KiB_RSS_128MiB")
	b.ReportMetric(float64(large.maxRSSKiB-small.maxRSSKiB), "KiB_RSS_delta")
	smallAlloc, largeAlloc := float64(small.allocBytes)/1024, float64(large.allocBytes)/1024
	b.ReportMetric(smallAlloc, "KiB_alloc_16MiB")
	b.ReportMetric(largeAlloc, "KiB_alloc_128MiB")
	b.ReportMetric(largeAlloc-smallAlloc, "KiB_alloc_delta")
}

// reporterUsage is what one reporter process used for one input.
type reporterUsage struct {
	maxRSSKiB  int64
	allocBytes uint64
}

func diagnosticUsage(b *testing.B, mebibytes int) reporterUsage {
	b.Helper()
	allocFile := filepath.Join(b.TempDir(), "alloc")
	cmd := exec.CommandContext(b.Context(), "/proc/self/exe", "-test.run=^TestDiagnosticSpillProcess$")
	// The last value of a repeated variable wins, so an inherited allocation file cannot redirect the count.
	cmd.Env = append(os.Environ(), reportProcess+"=1", reportAllocFile+"="+allocFile)
	input := newVolumeReader(mebibytes, false)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, io.Discard, io.Discard
	var exited *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exited) || exited.ExitCode() != 1 ||
		input.emitted != input.chunks || input.line.Len() != 0 {
		b.Fatalf("%d MiB reporter subprocess: %v, consumed %d/%d payload chunks", mebibytes, err, input.emitted, input.chunks)
	}
	allocated, err := readAllocationCount(allocFile)
	if err != nil {
		b.Fatalf("%d MiB reporter allocation count: %v", mebibytes, err)
	}
	return reporterUsage{maxRSSKiB: cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss, allocBytes: allocated}
}
