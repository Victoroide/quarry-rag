package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProgramsRunOnMacOSAndWindows(t *testing.T) {
	job := workflowJob(t, readWorkflowFile(t, "ci.yml"), "programs")
	require.NotContains(t, job, "if")
	require.NotContains(t, job, "continue-on-error")
	require.NotContains(t, job, "permissions", "the job keeps the read permission of the workflow")
	require.Equal(t, "${{ matrix.runner }}", job["runs-on"])
	require.Equal(t, map[string]any{
		"fail-fast": false,
		"matrix": map[string]any{"include": []any{
			map[string]any{"system": "macOS", "runner": "macos-latest"},
			map[string]any{"system": "Windows", "runner": "windows-latest"},
		}},
	}, job["strategy"])

	steps := workflowSteps(t, job)
	index := stepIndex(t, steps, runs("go test -short -count=1 -p 2 -timeout 3m ./client ./cmd/quarry-folder ./cmd/quarry-mcp ./internal/mcptools"))
	require.GreaterOrEqual(t, index, 0)
	require.NotContains(t, steps[index], "if")
	require.NotContains(t, steps[index], "continue-on-error")
}

// The step itself runs here, with a go command that prints a recorded result.
func TestWindowsLedgerStepNeedsBothTestsToPass(t *testing.T) {
	_, err := exec.LookPath("bash")
	if runtime.GOOS == "windows" || err != nil {
		require.NotEqual(t, "true", os.Getenv("GITHUB_ACTIONS"), "hosted runs need bash")
		t.Skip("requires bash")
	}
	steps := workflowSteps(t, workflowJob(t, readWorkflowFile(t, "ci.yml"), "windows-ledger"))
	index := stepIndex(t, steps, func(step map[string]any) bool { return step["run"] != nil })
	require.GreaterOrEqual(t, index, 0)
	require.Equal(t, "bash", steps[index]["shell"])
	script, ok := steps[index]["run"].(string)
	require.True(t, ok)

	const (
		intent = "TestCancellationBeforeIngestDispatchClearsIntent"
		lock   = "TestFixtureLedgerLockSurvivesRenameAndReleasesOnExit"
	)
	result := func(outcome, name string) string {
		return "=== RUN   " + name + "\n--- " + outcome + ": " + name + " (0.01s)\n"
	}
	for name, tc := range map[string]struct {
		output, status string
		passes         bool
	}{
		"both passed":     {result("PASS", intent) + result("PASS", lock) + "PASS\n", "0", true},
		"first missing":   {result("PASS", lock) + "PASS\n", "0", false},
		"second missing":  {result("PASS", intent) + "PASS\n", "0", false},
		"no tests to run": {"testing: warning: no tests to run\nPASS\n", "0", false},
		"first skipped":   {result("SKIP", intent) + result("PASS", lock) + "PASS\n", "0", false},
		"second skipped":  {result("PASS", intent) + result("SKIP", lock) + "PASS\n", "0", false},
		"longer name":     {result("PASS", intent) + result("PASS", lock+"Again") + "PASS\n", "0", false},
		"go test failed":  {result("PASS", intent) + result("PASS", lock) + "FAIL\n", "1", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "output"), []byte(tc.output), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "go.sh"), []byte("go() { cat output; return \"$STATUS\"; }\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "step.sh"), []byte(script), 0o600))
			// GitHub starts "shell: bash" with these options.
			cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-eo", "pipefail", "step.sh")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "BASH_ENV="+filepath.Join(dir, "go.sh"), "STATUS="+tc.status)
			out, err := cmd.CombinedOutput()
			if tc.passes {
				require.NoError(t, err, "%s", out)
				return
			}
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", out)
		})
	}
}
