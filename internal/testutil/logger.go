package testutil

import (
	"log"
	"log/slog"
	"testing"
)

// RestoreDefaultLogger restores the default slog logger and the log
// package's writer and flags when t and its subtests finish. slog.SetDefault
// also redirects the log package, and restoring the original default logger
// does not undo that. Tests that change the default logger must not run in
// parallel with tests that log.
func RestoreDefaultLogger(t testing.TB) {
	t.Helper()
	logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
}

// SetDefaultLogger makes logger the default slog logger until t finishes.
func SetDefaultLogger(t testing.TB, logger *slog.Logger) {
	t.Helper()
	RestoreDefaultLogger(t)
	slog.SetDefault(logger)
}
