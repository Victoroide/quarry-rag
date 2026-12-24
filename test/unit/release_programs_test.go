package unit

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// releasedPrograms lists every program of a release with its systems. The
// release scripts find the programs by themselves and compare the archives with
// their own list, so only this one shows that a program is missing or new.
var releasedPrograms = map[string][]string{
	"quarry-folder": {"linux", "darwin", "windows"},
	"quarry-mcp":    {"linux", "darwin", "windows"},
	"quarry-server": {"linux", "darwin"},
}

func releasedArchives(version string) []string {
	var archives []string
	for program, systems := range releasedPrograms {
		for _, system := range systems {
			extension := ".tar.gz"
			if system == "windows" {
				extension = ".zip"
			}
			for _, processor := range []string{"amd64", "arm64"} {
				archives = append(archives, strings.Join([]string{program, version, system, processor}, "_")+extension)
			}
		}
	}
	return archives
}

func TestReleaseHasEveryProgram(t *testing.T) {
	_, err := exec.LookPath("bash")
	if runtime.GOOS == "windows" || err != nil {
		require.NotEqual(t, "true", os.Getenv("GITHUB_ACTIONS"), "hosted runs need bash")
		t.Skip("requires bash")
	}
	cmd := exec.CommandContext(t.Context(), "bash", ".github/scripts/build-release.sh", "--list", "v1.2.3")
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	require.NoError(t, err)
	var listed []string
	for line := range strings.Lines(string(out)) {
		name, _, _ := strings.Cut(line, "\t")
		listed = append(listed, name)
	}
	require.ElementsMatch(t, releasedArchives("1.2.3"), listed)
}

func TestReleaseAttestsEveryArchive(t *testing.T) {
	steps := workflowSteps(t, workflowJob(t, readWorkflowFile(t, "release.yml"), "archives"))
	step := stepUsing(t, steps, "actions/attest-build-provenance")
	require.NotContains(t, step, "if")
	require.NotContains(t, step, "continue-on-error")
	subjects, ok := stepInputs(t, step)["subject-path"].(string)
	require.True(t, ok)
	for _, asset := range append(releasedArchives("1.2.3"), "quarry-rag_1.2.3_checksums.txt") {
		attested := false
		for _, pattern := range strings.Fields(subjects) {
			matched, err := path.Match(pattern, "dist/"+asset)
			require.NoError(t, err)
			attested = attested || matched
		}
		require.True(t, attested, asset)
	}
}

func TestReadmeNamesEveryProgramOfARelease(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	require.NoError(t, err)
	for line := range strings.Lines(string(readme)) {
		if strings.HasPrefix(line, "- **Release archives:**") {
			for program := range releasedPrograms {
				require.Contains(t, line, "`"+program+"`")
			}
			return
		}
	}
	t.Fatal("the README has no line about release archives")
}
