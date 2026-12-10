//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	processCaseEnv  = "QUARRY_REINDEX_PROCESS_CASE"
	processDSNEnv   = "QUARRY_REINDEX_PROCESS_DSN"
	processApplyEnv = "QUARRY_REINDEX_PROCESS_APPLY"

	processStdoutWrite = "stdout-write"
	processHelp        = "help"
	processActivate    = "activate"

	hostedDrainReason = "drain hosted work on the original source before activation (writing: 1, active: 0, retired: 0, cleanups: 0)"
)

// TestReindexProcess is the child of the report pipe tests. It runs the
// production exit-status wrapper in its own process, where SIGPIPE can be
// observed, and does nothing in a normal test run.
func TestReindexProcess(t *testing.T) {
	scenario := os.Getenv(processCaseEnv)
	if scenario == "" {
		t.Skip("child process of the report pipe tests")
	}
	os.Exit(runCommand(func() error {
		switch scenario {
		case processStdoutWrite:
			_, err := os.Stdout.Write([]byte("{}\n"))
			return err
		case processHelp:
			return flag.ErrHelp
		case processActivate:
			return activateInChild()
		}
		return errors.New("unknown process case " + scenario)
	}))
}

func activateInChild() error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pg, err := pgstore.NewClient(ctx, os.Getenv(processDSNEnv))
	if err != nil {
		return err
	}
	defer func() { _ = pg.Close(ctx) }()
	opts := defaultOptions()
	opts.Generation, opts.Activate, opts.Quiesce = activationTarget, true, 0
	opts.Apply = os.Getenv(processApplyEnv) == "true"
	return execute(ctx, deps{pg: pg}, opts, os.Stdout, time.Millisecond)
}

// runReindexProcess runs the test binary as the reindex command. It returns
// the wait status so a signal death is distinguishable from an exit status.
func runReindexProcess(ctx context.Context, scenario, dsn string, apply bool, stdout, stderr *os.File) (syscall.WaitStatus, error) {
	executable, err := os.Executable()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestReindexProcess$") // #nosec G204 -- executable is the current test binary from os.Executable.
	cmd.Env = append(os.Environ(), processCaseEnv+"="+scenario, processDSNEnv+"="+dsn, processApplyEnv+"="+boolText(apply))
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err = cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return 0, err
		}
	}
	return cmd.ProcessState.Sys().(syscall.WaitStatus), nil
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// brokenPipe returns the write end of a pipe whose reader is already closed.
func brokenPipe(t *testing.T) *os.File {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	t.Cleanup(func() { _ = writer.Close() })
	return writer
}

// capturePipe returns a pipe whose contents read returns once the writer is closed.
func capturePipe(t *testing.T) (writer *os.File, read func() string) {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	return writer, func() string {
		require.NoError(t, writer.Close())
		data, readErr := io.ReadAll(reader)
		require.NoError(t, readErr)
		return string(data)
	}
}

func requireExitStatus(t *testing.T, ws syscall.WaitStatus, want int) {
	t.Helper()
	require.False(t, ws.Signaled(), "the process ended on signal %v", ws.Signal())
	require.True(t, ws.Exited())
	require.Equal(t, want, ws.ExitStatus())
}

func TestRunCommandBrokenStdout(t *testing.T) {
	t.Run("write error", func(t *testing.T) {
		stderr, readStderr := capturePipe(t)
		ws, err := runReindexProcess(t.Context(), processStdoutWrite, "", false, brokenPipe(t), stderr)
		require.NoError(t, err)
		diagnostics := readStderr()
		requireExitStatus(t, ws, 1)
		require.Contains(t, diagnostics, "broken pipe")
		require.Contains(t, diagnostics, "ERROR reindex")
	})

	t.Run("help", func(t *testing.T) {
		stdout, readStdout := capturePipe(t)
		ws, err := runReindexProcess(t.Context(), processHelp, "", false, stdout, brokenPipe(t))
		require.NoError(t, err)
		requireExitStatus(t, ws, 0)
		require.Empty(t, readStdout())
	})

	t.Run("closed stdout and stderr", func(t *testing.T) {
		ws, err := runReindexProcess(t.Context(), processStdoutWrite, "", false, brokenPipe(t), brokenPipe(t))
		require.NoError(t, err)
		requireExitStatus(t, ws, 1)
	})
}

// hostedBrokenStdoutHarness prepares a verified, frozen target and returns
// the database client and the DSN the child connects with.
func hostedBrokenStdoutHarness(t *testing.T) (pg *pgstore.Client, dsn string) {
	t.Helper()
	pg = vectorDB(t)
	h := newHarness(t, &fixture{pg: pg}, "pinecone")
	h.attestSource()
	prepareHostedActivationReport(t, pg)
	return pg, pg.Pool.Config().ConnString()
}

// requireAdvisoryDrainDiagnostics checks the error of an advisory refusal whose
// report could not be written: the refusal, its counted reason and the write error.
func requireAdvisoryDrainDiagnostics(t *testing.T, diagnostics string) {
	t.Helper()
	require.Contains(t, diagnostics, "the generation is not ready for activation")
	require.Contains(t, diagnostics, hostedDrainReason)
	require.Contains(t, diagnostics, "broken pipe")
}

// requireLockedDrainDiagnostics checks the error of a refusal by the database
// guard whose report could not be written: the guard error, the counted reason
// and the write error. The advisory refusal text does not apply on this path.
func requireLockedDrainDiagnostics(t *testing.T, diagnostics string) {
	t.Helper()
	require.Contains(t, diagnostics, "SQLSTATE 55000")
	require.Contains(t, diagnostics, hostedDrainReason)
	require.Contains(t, diagnostics, "broken pipe")
	require.NotContains(t, diagnostics, "the generation is not ready for activation")
}

func TestReindexActivationBrokenStdout(t *testing.T) {
	t.Run("advisory preview", func(t *testing.T) {
		pg, dsn := hostedBrokenStdoutHarness(t)
		seedCutoverManifest(t, pg, "writing")
		before := hostedActivationState(t, pg, "")
		stderr, readStderr := capturePipe(t)
		ws, err := runReindexProcess(t.Context(), processActivate, dsn, false, brokenPipe(t), stderr)
		require.NoError(t, err)
		diagnostics := readStderr()
		requireExitStatus(t, ws, 1)
		requireAdvisoryDrainDiagnostics(t, diagnostics)
		require.Equal(t, before, hostedActivationState(t, pg, ""))
	})

	t.Run("advisory apply", func(t *testing.T) {
		pg, dsn := hostedBrokenStdoutHarness(t)
		seedCutoverManifest(t, pg, "writing")
		before := hostedActivationState(t, pg, "")
		stderr, readStderr := capturePipe(t)
		ws, err := runReindexProcess(t.Context(), processActivate, dsn, true, brokenPipe(t), stderr)
		require.NoError(t, err)
		diagnostics := readStderr()
		requireExitStatus(t, ws, 1)
		requireAdvisoryDrainDiagnostics(t, diagnostics)
		require.Equal(t, before, hostedActivationState(t, pg, ""))
		fenceCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		fence, fenceErr := pg.FenceGeneration(fenceCtx, activationTarget)
		require.NoError(t, fenceErr, "the child must release the generation fence")
		fence.Close(fenceCtx)
	})

	t.Run("locked apply", func(t *testing.T) {
		pg, dsn := hostedBrokenStdoutHarness(t)
		late := uuid.NewString()
		before := hostedActivationState(t, pg, late)
		stderr, readStderr := capturePipe(t)
		stdout := brokenPipe(t)
		var ws syscall.WaitStatus
		err := runActivationWithLateManifest(t.Context(), t, pg, late, func(ctx context.Context) error {
			var runErr error
			ws, runErr = runReindexProcess(ctx, processActivate, dsn, true, stdout, stderr)
			return runErr
		})
		require.NoError(t, err)
		diagnostics := readStderr()
		requireExitStatus(t, ws, 1)
		requireLockedDrainDiagnostics(t, diagnostics)
		require.Equal(t, before, hostedActivationState(t, pg, late))
		state, stateErr := pg.VectorState(t.Context())
		require.NoError(t, stateErr)
		require.Equal(t, "legacy", state.Active)
	})

	t.Run("healthy output", func(t *testing.T) {
		pg, dsn := hostedBrokenStdoutHarness(t)
		seedCutoverManifest(t, pg, "writing")
		stdout, readStdout := capturePipe(t)
		stderr, readStderr := capturePipe(t)
		ws, err := runReindexProcess(t.Context(), processActivate, dsn, false, stdout, stderr)
		require.NoError(t, err)
		diagnostics, report := readStderr(), readStdout()
		requireExitStatus(t, ws, 1)
		require.Contains(t, diagnostics, "the generation is not ready for activation")
		require.NotContains(t, diagnostics, "broken pipe")
		var rep controlReport
		require.NoError(t, json.NewDecoder(strings.NewReader(report)).Decode(&rep))
		require.NotNil(t, rep.Ready)
		require.False(t, *rep.Ready)
		require.Equal(t, []string{hostedDrainReason}, rep.Reasons)
		require.Equal(t, &pgstore.HostedManifestCutoverCounts{Writing: 1}, rep.HostedManifestCutover)
	})

	t.Run("closed stderr", func(t *testing.T) {
		pg, dsn := hostedBrokenStdoutHarness(t)
		seedCutoverManifest(t, pg, "writing")
		before := hostedActivationState(t, pg, "")
		ws, err := runReindexProcess(t.Context(), processActivate, dsn, false, brokenPipe(t), brokenPipe(t))
		require.NoError(t, err)
		requireExitStatus(t, ws, 1)
		require.Equal(t, before, hostedActivationState(t, pg, ""))
	})

	t.Run("applied", func(t *testing.T) {
		pg, dsn := hostedBrokenStdoutHarness(t)
		stderr, readStderr := capturePipe(t)
		ws, err := runReindexProcess(t.Context(), processActivate, dsn, true, brokenPipe(t), stderr)
		require.NoError(t, err)
		diagnostics := readStderr()
		requireExitStatus(t, ws, 1)
		require.Contains(t, diagnostics, `generation \"g2\" was activated, but its report could not be written`)
		require.Contains(t, diagnostics, "broken pipe")
		state, stateErr := pg.VectorState(t.Context())
		require.NoError(t, stateErr)
		require.Equal(t, activationTarget, state.Active)
	})
}
