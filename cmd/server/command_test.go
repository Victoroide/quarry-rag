package main

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// startWithoutArguments is main for a test binary that runs as the service: its own
// arguments are those of the test, and the service takes none.
func startWithoutArguments() {
	if status := start(nil); status != 0 {
		os.Exit(status)
	}
}

func runCommand(args []string, start func() error, check func() int) (status int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	status = command(args, &out, &errOut, start, check)
	return status, out.String(), errOut.String()
}

func TestCommandStartsTheServiceWithoutArguments(t *testing.T) {
	started, checked := 0, 0
	status, stdout, stderr := runCommand(nil, func() error { started++; return nil }, func() int { checked++; return 0 })
	require.Zero(t, status)
	require.Equal(t, []int{1, 0}, []int{started, checked})
	require.Empty(t, stdout+stderr)
}

func TestCommandEndsWithOneWhenTheServiceFails(t *testing.T) {
	status, _, _ := runCommand(nil, func() error { return errors.New("stopped") }, func() int { return 0 })
	require.Equal(t, 1, status)
}

func TestCommandChecksTheSetup(t *testing.T) {
	for _, result := range []int{0, 1} {
		started := false
		status, _, stderr := runCommand([]string{"check"}, func() error { started = true; return nil }, func() int { return result })
		require.Equal(t, result, status)
		require.False(t, started, "the check does not start the service")
		require.Empty(t, stderr)
	}
}

// An argument that the server does not know ends it with a sentence and the list of
// what it accepts, and starts nothing.
func TestCommandRefusesAnUnknownArgument(t *testing.T) {
	for _, args := range [][]string{{"serve"}, {"Check"}, {"--version"}, {"-v"}, {"check", "now"}, {"check", "-v"}, {"", "check"}, {"check", ""}} {
		started, checked := false, false
		status, stdout, stderr := runCommand(args, func() error { started = true; return nil }, func() int { checked = true; return 0 })
		require.Equal(t, 2, status, "%q", args)
		require.False(t, started || checked, "%q", args)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "usage:\n  server          start the service\n  server check    ask every server that the settings name one small question\n")
		require.Regexp(t, `^(unknown argument|server check takes no argument)`, stderr)
	}
}

func TestCommandShowsItsHelp(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		status, stdout, stderr := runCommand([]string{arg}, func() error { return errors.New("started") }, func() int { return 1 })
		require.Zero(t, status)
		require.Equal(t, usage, stdout)
		require.Empty(t, stderr)
	}
}
