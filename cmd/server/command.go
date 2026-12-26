package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

// usage lists what the server accepts on its command line.
const usage = `usage:
  server          start the service
  server check    ask every server that the settings name one small question
`

// exitUsage is the exit status of a command line that the server does not know.
const exitUsage = 2

// command runs what the arguments ask for and returns the exit status. Without
// arguments it starts the service. start and check are the two commands.
func command(args []string, stdout, stderr io.Writer, start func() error, check func() int) int {
	switch {
	case len(args) == 0:
		if err := start(); err != nil {
			slog.Error("server error: " + err.Error())
			return 1
		}
		return 0
	case len(args) == 1 && args[0] == "check":
		return check()
	case len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help"):
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	case args[0] == "check":
		_, _ = fmt.Fprintf(stderr, "server check takes no argument, but got %q\n%s", args[1], usage)
	default:
		_, _ = fmt.Fprintf(stderr, "unknown argument %q\n%s", args[0], usage)
	}
	return exitUsage
}

// checkCommand runs `server check` until it ends or a signal stops it. It writes
// nothing to the log: the report is its output.
func checkCommand() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runCheck(ctx, os.Stdout, defaultCheckDeps())
}
