package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// runStackCheck runs a check script in a copy of the files that it reads, with stand-ins for
// docker and for every program that changes the machine. docker is the body of the stand-in.
// It returns the output and the calls of docker.
func runStackCheck(t *testing.T, script, docker string) (output string, calls []string) {
	t.Helper()
	_, bashErr := exec.LookPath("bash")
	if runtime.GOOS == "windows" || bashErr != nil {
		require.NotEqual(t, "true", os.Getenv("GITHUB_ACTIONS"), "hosted runs need bash")
		t.Skip("requires bash")
	}
	tree, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{script, "README.md", "docs/deployment.md", "docker-compose.local.yml"} {
		target := filepath.Join(tree, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
		require.NoError(t, os.WriteFile(target, []byte(guideText(t, name)), 0o600))
	}
	log := filepath.Join(bin, "calls")
	require.NoError(t, os.WriteFile(log, nil, 0o600))
	for name, body := range map[string]string{
		"docker":  "printf '%s\\n' \"$*\" >> '" + log + "'\n" + docker,
		"sudo":    "exit 0",
		"nproc":   "echo 4",
		"free":    "printf 'head\\nMem: 8000 100 1 1 1 1\\n'",
		"df":      "printf 'Avail\\n9999\\n'",
		"sleep":   "exit 0",
		"python3": "exit 1",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700)) // #nosec G306 -- stand-in programs of the test
	}
	if script == localStackScript {
		// This checkout has the settings of the stack that runs already.
		require.NoError(t, os.WriteFile(filepath.Join(tree, ".env.local"), []byte("QUARRY_POSTGRES_PASSWORD=x\nQUARRY_SERVICE_TOKEN=x\n"), 0o600))
	}
	command := exec.CommandContext(t.Context(), "bash", filepath.Join(tree, filepath.FromSlash(script))) // #nosec G204 -- scripts of the repository
	command.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "COMPOSE_PROJECT_NAME=somebody", "TMPDIR="+t.TempDir())
	out, err := command.CombinedOutput()
	require.Error(t, err, string(out))
	data, err := os.ReadFile(log) // #nosec G304 -- temporary directory
	require.NoError(t, err)
	return string(out), strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestStackChecksLeaveAnEarlierStackAlone(t *testing.T) {
	const earlier = `case "$*" in 'volume ls '*) echo quarry-local_pgdata;; esac`
	for _, script := range localStackJobs {
		t.Run(filepath.Base(script), func(t *testing.T) {
			out, calls := runStackCheck(t, script, earlier)
			require.Contains(t, out, "the machine has an earlier stack, and this check would delete it: quarry-local_pgdata")
			require.Len(t, calls, 1, "after the look, docker is not called again: %v", calls)
			require.True(t, strings.HasPrefix(calls[0], "volume ls -q "), calls[0])
		})
	}
}

// A check that fails before its first start has no stack of its own to delete.
func TestStackChecksDeleteNothingBeforeTheirFirstStart(t *testing.T) {
	const noVersion = `case "$*" in *version*) exit 1;; esac`
	for _, script := range localStackJobs {
		t.Run(filepath.Base(script), func(t *testing.T) {
			if script == localStackScript && exec.CommandContext(t.Context(), "bash", "-c", "declare -A a").Run() != nil {
				t.Skip("this bash is older than the script needs")
			}
			_, calls := runStackCheck(t, script, noVersion)
			require.Greater(t, len(calls), 1, "the check began")
			for _, call := range calls {
				require.NotRegexp(t, deletesVolumes, call)
			}
		})
	}
}

// Both scripts mark the start of their stack, and delete volumes only behind that mark.
func TestStackChecksMarkTheirStart(t *testing.T) {
	for _, script := range localStackJobs {
		text := guideText(t, script)
		require.Contains(t, text, "\nunset COMPOSE_PROJECT_NAME\n", script)
		require.Contains(t, text, "\nstarted=\n", script)
		require.Contains(t, text, `if [ -n "$started" ]; then`, script)
		require.Equal(t, 1, strings.Count(text, "started=1\n"), script)
	}
}
