package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	localStackScript = ".github/scripts/local-stack-check.sh"
	tikaStackScript  = ".github/scripts/tika-stack-check.sh"
)

// localStackJobs names the script of each job.
var localStackJobs = map[string]string{"check": localStackScript, "tika": tikaStackScript}

// The guide changes with every release, so the workflow compares its commands
// first and runs the check only when one of them changed.
func TestLocalStackWorkflowRunsOnlyForTheFilesOfTheStack(t *testing.T) {
	workflow := readWorkflowFile(t, "local-stack.yml")
	on, ok := workflow["on"].(map[string]any)
	require.True(t, ok, "expected on to be a mapping")
	require.Len(t, on, 2, "the workflow runs on a pull request and by hand, nothing else, no schedule")
	require.Contains(t, on, "workflow_dispatch")
	pull, ok := on["pull_request"].(map[string]any)
	require.True(t, ok)
	require.ElementsMatch(t, []any{
		"Dockerfile",
		"README.md",
		"docker-compose.local.yml",
		"docker-compose.tika.json",
		"docker-compose.tika.yml",
		localStackScript,
		tikaStackScript,
		".github/workflows/local-stack.yml",
		"docs/deployment.md",
	}, pull["paths"])
	require.Len(t, workflow["jobs"], len(localStackJobs))
	for name, script := range localStackJobs {
		steps := workflowSteps(t, workflowJob(t, workflow, name))
		require.Equal(t, "steps.commands.outputs.run == 'true'", steps[len(steps)-1]["if"])
		require.Equal(t, script, steps[len(steps)-1]["run"])
		require.Contains(t, steps[1]["run"], script, "a change of the script runs the job")
	}
}

func TestLocalStackWorkflowHasTheSmallestRights(t *testing.T) {
	text := workflowText(t, "local-stack.yml")
	workflow := readWorkflowFile(t, "local-stack.yml")
	require.Equal(t, map[string]any{"contents": "read"}, workflow["permissions"])
	require.NotContains(t, text, "actions/cache")
	require.NotContains(t, text, "cache-from")
	require.NotContains(t, text, "secrets.")
	pinned := regexp.MustCompile(`uses: [\w./-]+@[0-9a-f]{40} # v\d+\.\d+\.\d+`)
	for name := range localStackJobs {
		job := workflowJob(t, workflow, name)
		require.Nil(t, job["permissions"])
		timeout, ok := job["timeout-minutes"].(int)
		require.True(t, ok, "the job needs a time limit")
		require.LessOrEqual(t, timeout, 60)
		for _, step := range workflowSteps(t, job) {
			if uses, ok := step["uses"].(string); ok {
				require.Regexp(t, pinned, "uses: "+uses+" # v0.0.0", "pin %s to a commit", uses)
			}
		}
		checkout := stepUsing(t, workflowSteps(t, job), "actions/checkout")
		require.Equal(t, map[string]any{"persist-credentials": false, "fetch-depth": 2}, checkout["with"])
	}
}

func TestTikaStackScriptTakesItsCommandsFromTheGuide(t *testing.T) {
	path := filepath.Join("..", "..", filepath.FromSlash(tikaStackScript))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&0o111, "the script must be executable")
	data, err := os.ReadFile(path) // #nosec G304 -- fixed path in the repository
	require.NoError(t, err)
	require.Contains(t, string(data), "set -euo pipefail")
	require.NotContains(t, string(data), "tika:9998", "the script must read this from the guide")
	if _, err = exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}
	out, err := exec.CommandContext(t.Context(), "bash", path, "--commands").CombinedOutput() // #nosec G204 -- script of the repository
	require.NoError(t, err, string(out))
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	require.Len(t, lines, 2)
	for _, line := range lines {
		require.True(t, strings.HasPrefix(line, "docker compose -f docker-compose.local.yml -f docker-compose.tika.yml --env-file .env.local "), line)
	}
	require.Contains(t, lines[0], " up ")
	require.Contains(t, lines[1], "/version")
}

// The script takes its commands from the README, so the README is the test and the
// script holds no copy that can differ from it.
func TestLocalStackScriptTakesItsCommandsFromTheReadme(t *testing.T) {
	path := filepath.Join("..", "..", filepath.FromSlash(localStackScript))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&0o111, "the script must be executable")
	data, err := os.ReadFile(path) // #nosec G304 -- fixed path in the repository
	require.NoError(t, err)
	script := string(data)
	require.Contains(t, script, "set -euo pipefail")
	for _, copied := range []string{"include_citations", `"doc_type"`, "qwen3", "X-Service-Token", "/usr/share/quarry-rag/docker-compose.local.yml"} {
		require.NotContains(t, script, copied, "the script must read this from the README")
	}

	if _, err = exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}
	out, err := exec.CommandContext(t.Context(), "bash", path, "--list").CombinedOutput() // #nosec G204 -- script of the repository
	require.NoError(t, err, string(out))
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	require.GreaterOrEqual(t, len(lines), 8)
	require.LessOrEqual(t, len(lines), 16, "the README is a short start, not a manual")
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"mkdir -p quarry && cd quarry", "image=ghcr.io/victoroide/quarry-rag:", "/usr/share/quarry-rag/docker-compose.local.yml",
		"umask 077", "/dev/urandom", ".env.local", "--profile models up", "/app/server check", "/ingest", "/documents", "/query", "include_citations",
	} {
		require.Contains(t, joined, want)
	}
	require.Len(t, regexp.MustCompile(`(?m)^image=ghcr\.io/victoroide/quarry-rag:\d+\.\d+\.\d+$`).FindAllString(joined, -1), 1, "the README names the image once, in a line that a release script can replace")

	// The version of a release is not published yet when its pull request runs, so
	// the version alone must not start the job.
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	require.NoError(t, err)
	guide, err := filepath.Abs(filepath.Join("..", "..", "docs", "deployment.md"))
	require.NoError(t, err)
	dir := t.TempDir()
	next, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, next.Close()) }()
	commands := func(text string) string {
		require.NoError(t, next.WriteFile("README.md", []byte(text), 0o600))
		out, err := exec.CommandContext(t.Context(), "bash", path, "--commands", guide, filepath.Join(dir, "README.md")).CombinedOutput() // #nosec G204 -- script of the repository
		require.NoError(t, err, string(out))
		return string(out)
	}
	released := regexp.MustCompile(`quarry-rag:\d+\.\d+\.\d+`).ReplaceAllString(string(readme), "quarry-rag:99.0.0")
	require.NotEqual(t, string(readme), released)
	require.Equal(t, commands(string(readme)), commands(released))
	require.NotEqual(t, commands(string(readme)), commands(strings.Replace(string(readme), "mkdir -p quarry", "mkdir -p other", 1)))
}

// Ollama listens on every address when OLLAMA_HOST names only a port, so the
// command of the guide must not start it without the bridge address.
func TestGuideStartsOllamaOnTheHostOnlyWithAnAddress(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}
	out, err := exec.CommandContext(t.Context(), "bash", filepath.Join("..", "..", filepath.FromSlash(localStackScript)), "--commands").CombinedOutput() // #nosec G204 -- script of the repository
	require.NoError(t, err, string(out))
	serve := regexp.MustCompile(`(?m)^OLLAMA_HOST=.* ollama serve$`).FindString(string(out))
	require.NotEmpty(t, serve)
	stub := `ollama() { echo "started on $OLLAMA_HOST"; }; `
	out, err = exec.CommandContext(t.Context(), "bash", "-c", stub+"BRIDGE=172.17.0.1; "+serve).CombinedOutput() // #nosec G204 -- command of the guide with a stub
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "started on 172.17.0.1:11434")
	out, err = exec.CommandContext(t.Context(), "bash", "-c", stub+"BRIDGE=; "+serve).CombinedOutput() // #nosec G204 -- command of the guide with a stub
	require.Error(t, err)
	require.NotContains(t, string(out), "started")
}

func TestDevelopmentGuideListsTheLocalStackWorkflow(t *testing.T) {
	guide, err := os.ReadFile(filepath.Join("..", "..", "docs", "development.md"))
	require.NoError(t, err)
	require.Contains(t, string(guide), "[Local stack](../.github/workflows/local-stack.yml)")
}
