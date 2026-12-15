package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// reportPeakFile names the file where the peak-measuring reporter process
// writes its own peak resident set size in KiB.
const reportPeakFile = "QUARRY_TESTREPORT_PEAK_FILE"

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

// TestDiagnosticSpillPeakProcess runs the reporter as the command does and
// writes the peak resident set size of this process's own memory image. The
// usage that wait4 reports for a child also counts the image that execve
// replaced, which is the parent's.
func TestDiagnosticSpillPeakProcess(*testing.T) {
	path := os.Getenv(reportPeakFile)
	if os.Getenv(reportProcess) != "1" || path == "" {
		return
	}
	os.Exit(peakReport(path))
}

func peakReport(path string) int {
	status := reportMain([]string{"-diagnostic-spill"}, os.Stdin, os.Stdout, os.Stderr)
	data, err := os.ReadFile("/proc/self/status")
	var kib uint64
	if err == nil {
		kib, err = parseVMHWM(data)
	}
	if err == nil {
		err = writeCount(path, kib)
	}
	if err != nil {
		printf(os.Stderr, "testreport: peak resident set size: %v\n", err)
		return 3
	}
	return status
}

// parseVMHWM returns the VmHWM value of a /proc/<pid>/status file in KiB.
func parseVMHWM(status []byte) (uint64, error) {
	var value string
	found := false
	for line := range strings.SplitSeq(string(status), "\n") {
		line = strings.TrimSuffix(line, "\r")
		rest, ok := strings.CutPrefix(line, "VmHWM:")
		if !ok {
			continue
		}
		if found {
			return 0, errors.New("repeated VmHWM line")
		}
		found = true
		value = strings.Trim(rest, " \t")
	}
	if !found {
		return 0, errors.New("no VmHWM line")
	}
	digits, ok := strings.CutSuffix(value, " kB")
	if !ok {
		return 0, fmt.Errorf("VmHWM %q is not in kB", value)
	}
	kib, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse VmHWM %q: %w", value, err)
	}
	return kib, nil
}

// BenchmarkDiagnosticSpillPeakRSS runs each input in fresh Linux reporter
// processes. One child measures its own peak resident set size from VmHWM in
// /proc/self/status, because the usage reported for a child also counts the
// parent's image that execve replaced; the guard fails when the 128 MiB peak
// exceeds the 16 MiB peak by more than 32 MiB. A second child counts allocated
// bytes with the collector off. Measured across five -benchtime=1x runs on
// linux/arm64 (10-core Apple M5), peaks spread by about 2 MiB (16 MiB: 2,064
// KiB; 128 MiB: 2,224 KiB) and allocation counts spread by at most 22 KiB
// (16 MiB: 6 KiB; 128 MiB: 22 KiB; delta: 17 KiB).
func BenchmarkDiagnosticSpillPeakRSS(b *testing.B) {
	const maxRSSIncreaseKiB int64 = 32 * 1024
	var small, large reporterUsage
	for b.Loop() {
		small = diagnosticUsage(b, 16)
		large = diagnosticUsage(b, 128)
		deltaKiB := rssDeltaKiB(b, small.maxRSSKiB, large.maxRSSKiB)
		if deltaKiB > maxRSSIncreaseKiB {
			b.Fatalf("peak RSS increased by %d KiB (16 MiB stream: %d KiB, 128 MiB stream: %d KiB)",
				deltaKiB, small.maxRSSKiB, large.maxRSSKiB)
		}
		verifyReusedDiagnosticVolume(b, 1536)
	}
	deltaKiB := rssDeltaKiB(b, small.maxRSSKiB, large.maxRSSKiB)
	b.ReportMetric(float64(small.maxRSSKiB), "KiB_RSS_16MiB")
	b.ReportMetric(float64(large.maxRSSKiB), "KiB_RSS_128MiB")
	b.ReportMetric(float64(deltaKiB), "KiB_RSS_delta")
	smallAlloc, largeAlloc := float64(small.allocBytes)/1024, float64(large.allocBytes)/1024
	b.ReportMetric(smallAlloc, "KiB_alloc_16MiB")
	b.ReportMetric(largeAlloc, "KiB_alloc_128MiB")
	b.ReportMetric(largeAlloc-smallAlloc, "KiB_alloc_delta")
}

// reporterUsage is what the reporter processes used for one input.
type reporterUsage struct {
	maxRSSKiB  uint64
	allocBytes uint64
}

const (
	peakReporterEntry  = "^TestDiagnosticSpillPeakProcess$"
	allocReporterEntry = "^TestDiagnosticSpillProcess$"
)

func rssDeltaKiB(b *testing.B, small, large uint64) int64 {
	b.Helper()
	if large >= small {
		diff := large - small
		// VmHWM values fit in KiB uint64; bound the conversion for gosec.
		if diff > math.MaxInt64 {
			b.Fatalf("peak RSS delta out of range: small=%d KiB, large=%d KiB", small, large)
			return 0
		}
		return int64(diff)
	}
	diff := small - large
	// VmHWM values fit in KiB uint64; bound the conversion for gosec.
	if diff > math.MaxInt64 {
		b.Fatalf("peak RSS delta out of range: small=%d KiB, large=%d KiB", small, large)
		return 0
	}
	return -int64(diff)
}

func reporterCommand(ctx context.Context, entry, fileVar, file string) *exec.Cmd {
	var cmd *exec.Cmd
	switch entry {
	case peakReporterEntry:
		cmd = exec.CommandContext(ctx, "/proc/self/exe", "-test.run="+peakReporterEntry)
	case allocReporterEntry:
		cmd = exec.CommandContext(ctx, "/proc/self/exe", "-test.run="+allocReporterEntry)
	default:
		panic("unexpected reporter test entry: " + entry)
	}
	// The last value of a repeated variable wins, so an inherited file variable cannot redirect the count.
	cmd.Env = append(os.Environ(), reportProcess+"=1", fileVar+"="+file)
	return cmd
}

// runReporterChild runs one reporter process on a generated stream of the
// given size and returns the count it wrote to the file named by fileVar.
func runReporterChild(b *testing.B, mebibytes int, entry, fileVar string) uint64 {
	b.Helper()
	file := filepath.Join(b.TempDir(), "count")
	cmd := reporterCommand(b.Context(), entry, fileVar, file)
	input := newVolumeReader(mebibytes, false)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, io.Discard, io.Discard
	var exited *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exited) || exited.ExitCode() != 1 ||
		input.emitted != input.chunks || input.line.Len() != 0 {
		b.Fatalf("%d MiB reporter subprocess (%s): %v, consumed %d/%d payload chunks", mebibytes, entry, err, input.emitted, input.chunks)
	}
	count, err := readCount(file)
	if err != nil {
		b.Fatalf("%d MiB reporter count (%s): %v", mebibytes, entry, err)
	}
	return count
}

func diagnosticUsage(b *testing.B, mebibytes int) reporterUsage {
	b.Helper()
	peak := runReporterChild(b, mebibytes, peakReporterEntry, reportPeakFile)
	allocated := runReporterChild(b, mebibytes, allocReporterEntry, reportAllocFile)
	if peak == 0 {
		b.Fatalf("%d MiB reporter reported a zero peak resident set size", mebibytes)
	}
	return reporterUsage{maxRSSKiB: peak, allocBytes: allocated}
}

func TestParseVMHWM(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		want    uint64
		wantErr string
	}{
		{
			name:   "kernel format with surrounding fields",
			status: "Name:\ttestreport.test\nVmPeak:\t  123456 kB\nVmHWM:\t   16376 kB\nVmRSS:\t   12000 kB\n",
			want:   16376,
		},
		{
			name:   "zero is accepted by parser",
			status: "VmHWM:\t       0 kB\n",
			want:   0,
		},
		{
			name:   "CRLF line ending",
			status: "Name:\ttest\r\nVmHWM:\t   16376 kB\r\n",
			want:   16376,
		},
		{
			name:   "final line without newline",
			status: "Name:\ttest\nVmHWM:\t   16376 kB",
			want:   16376,
		},
		{
			name:   "prefix collision before exact line",
			status: "VmHWMx:\t   99999 kB\nVmHWM:\t   16376 kB\n",
			want:   16376,
		},
		{
			name:    "prefix collision only",
			status:  "VmHWMx:\t   99999 kB\n",
			wantErr: "no VmHWM line",
		},
		{
			name:    "missing VmHWM line",
			status:  "Name:\ttest\nVmRSS:\t   12000 kB\n",
			wantErr: "no VmHWM line",
		},
		{
			name:    "empty status",
			status:  "",
			wantErr: "no VmHWM line",
		},
		{
			name:    "unit MB instead of kB",
			status:  "VmHWM:\t   16376 MB\n",
			wantErr: "is not in kB",
		},
		{
			name:    "missing unit",
			status:  "VmHWM:\t   16376\n",
			wantErr: "is not in kB",
		},
		{
			name:    "missing space before unit",
			status:  "VmHWM:\t   16376kB\n",
			wantErr: "is not in kB",
		},
		{
			name:    "non-numeric value",
			status:  "VmHWM:\t   abc kB\n",
			wantErr: "parse VmHWM",
		},
		{
			name:    "negative value",
			status:  "VmHWM:\t   -1 kB\n",
			wantErr: "parse VmHWM",
		},
		{
			name:    "overflowing value",
			status:  "VmHWM:\t   99999999999999999999 kB\n",
			wantErr: "parse VmHWM",
		},
		{
			name:    "repeated VmHWM line",
			status:  "VmHWM:\t   16376 kB\nVmHWM:\t   20000 kB\n",
			wantErr: "repeated VmHWM line",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVMHWM([]byte(tc.status))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseVMHWM(%q) = (%d, %v), want error containing %q", tc.status, got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseVMHWM(%q) = (%d, %v), want (%d, nil)", tc.status, got, err, tc.want)
			}
		})
	}
}

func runPeakReport(t *testing.T, peakFile string) (status int, stderr string) {
	t.Helper()
	cmd := reporterCommand(t.Context(), peakReporterEntry, reportPeakFile, peakFile)
	var diagnostics bytes.Buffer
	cmd.Stdin = strings.NewReader(stream(t,
		event{Action: "output", Package: "a", Test: "TestA", Output: "test output\n"},
		event{Action: "pass", Package: "a", Test: "TestA"},
		event{Action: "pass", Package: "a"},
	))
	cmd.Stdout, cmd.Stderr = io.Discard, &diagnostics
	runErr := cmd.Run()
	var exited *exec.ExitError
	switch {
	case runErr == nil:
		return 0, diagnostics.String()
	case errors.As(runErr, &exited):
		return exited.ExitCode(), diagnostics.String()
	}
	t.Fatalf("run the peak-measuring reporter process: %v", runErr)
	return -1, ""
}

func TestPeakReportWritesPeak(t *testing.T) {
	inherited := filepath.Join(t.TempDir(), "inherited")
	t.Setenv(reportPeakFile, inherited)
	path := filepath.Join(t.TempDir(), "peak")
	if status, stderr := runPeakReport(t, path); status != 0 {
		t.Fatalf("peak reporter exit %d, stderr %q", status, stderr)
	}
	if _, err := os.Stat(inherited); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inherited peak file %q exists or was inaccessible: %v", inherited, err)
	}
	peak, err := readCount(path)
	if err != nil || peak == 0 {
		t.Fatalf("peak RSS = %d, %v, want a positive decimal count and a newline", peak, err)
	}
}

func TestPeakReportWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "peak")
	status, stderr := runPeakReport(t, path)
	if status != 3 || stderr == "" {
		t.Fatalf("exit %d, stderr %q, want status 3 and a message", status, stderr)
	}
}

func TestDiagnosticSpillPeakExcludesParent(t *testing.T) {
	const ballastBytes = 128 << 20
	ballast := make([]byte, ballastBytes)
	for i := 0; i < len(ballast); i += 4096 {
		ballast[i] = 1
	}
	peakFile := filepath.Join(t.TempDir(), "peak")
	cmd := reporterCommand(t.Context(), peakReporterEntry, reportPeakFile, peakFile)
	input := newVolumeReader(1, false)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, io.Discard, io.Discard
	var exited *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exited) || exited.ExitCode() != 1 ||
		input.emitted != input.chunks || input.line.Len() != 0 {
		t.Fatalf("1 MiB peak reporter subprocess: %v, consumed %d/%d payload chunks", err, input.emitted, input.chunks)
	}
	runtime.KeepAlive(ballast)
	peak, err := readCount(peakFile)
	if err != nil || peak == 0 {
		t.Fatalf("peak RSS = %d, %v, want a positive count", peak, err)
	}
	t.Logf("1 MiB reporter peak RSS with 128 MiB parent ballast: %d KiB", peak)
	if peak >= 64*1024 {
		t.Fatalf("peak RSS = %d KiB, want < %d KiB (parent ballast leaked into child peak)", peak, 64*1024)
	}
}
