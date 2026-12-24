package unit

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// The step itself runs here, with an archive that holds a script in place of the program.
func TestReleaseCheckStartsTheFolderProgram(t *testing.T) {
	_, err := exec.LookPath("bash")
	if runtime.GOOS == "windows" || err != nil {
		require.NotEqual(t, "true", os.Getenv("GITHUB_ACTIONS"), "hosted runs need bash")
		t.Skip("requires bash")
	}
	workflow := readWorkflowFile(t, "release-check.yml")
	job := workflowJob(t, workflow, "archive-targets")
	steps := workflowSteps(t, job)
	index := stepIndex(t, steps, func(step map[string]any) bool { return step["name"] == "Start quarry-folder from its archive" })
	require.Greater(t, index, stepIndex(t, steps, func(step map[string]any) bool { return step["name"] == "Build and verify release archives" }))
	step := steps[index]
	require.Equal(t, "bash", step["shell"])
	require.Equal(t, "${{ matrix.group == 'first' }}", step["if"])
	require.NotContains(t, step, "continue-on-error")
	include := job["strategy"].(map[string]any)["matrix"].(map[string]any)["include"].([]any)
	first := include[0].(map[string]any)
	require.Equal(t, "first", first["group"])
	require.Contains(t, first["targets"], "linux/amd64", "the runner can start only its own archive")
	tag := workflow["env"].(map[string]any)["RELEASE_CHECK_TAG"].(string)

	const root = "quarry-folder_0.0.0-check_linux_amd64"
	for name, tc := range map[string]struct {
		archive, program string
		passes           bool
	}{
		"usage":           {root, "test \"$1\" = --help && echo '  quarry-folder apply DIR'", true},
		"another program": {root, "echo other", false},
		"does not start":  {root, "echo '  quarry-folder apply DIR'; exit 1", false},
		"no archive":      {"quarry-mcp_0.0.0-check_linux_amd64", "echo '  quarry-folder apply DIR'", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeProgramArchive(t, filepath.Join(dir, "dist", tc.archive+".tar.gz"), tc.archive+"/quarry-folder", "#!/bin/sh\n"+tc.program+"\n")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "step.sh"), []byte(step["run"].(string)), 0o600))
			cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-eo", "pipefail", "step.sh")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "RELEASE_CHECK_TAG="+tag)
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

func writeProgramArchive(t *testing.T, path, name, content string) {
	t.Helper()
	var data bytes.Buffer
	compressed := gzip.NewWriter(&data)
	archive := tar.NewWriter(compressed)
	require.NoError(t, archive.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}))
	_, err := archive.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	require.NoError(t, compressed.Close())
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data.Bytes(), 0o600))
}
