package unit

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	testShardScript = ".github/scripts/test-shard.sh"
	testShardTimes  = ".github/scripts/test-seconds.txt"
	modulePath      = "github.com/Victoroide/quarry-rag/"
	storePackage    = "internal/store/postgres"
)

// completeShards reports an error unless shards names each shard of one count
// once, as <index>/<count>.
func completeShards(shards []string) error {
	want := make([]string, len(shards))
	for i := range want {
		want[i] = fmt.Sprintf("%d/%d", i+1, len(shards))
	}
	if got := slices.Sorted(slices.Values(shards)); len(got) == 0 || !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		return fmt.Errorf("shards are %v, want shards 1 to %d once each", got, len(shards))
	}
	return nil
}

// moduleShardJobs returns the shard of each CI job that runs one of the module.
func moduleShardJobs(t *testing.T) map[string]string {
	t.Helper()
	shards := make(map[string]string)
	for id, value := range readWorkflowFile(t, "ci.yml")["jobs"].(map[string]any) {
		env, _ := value.(map[string]any)["env"].(map[string]any)
		if shard, ok := env["MODULE_SHARD"].(string); ok {
			shards[id] = shard
		}
	}
	return shards
}

// testShard runs the script and returns the packages of one shard, relative to
// the module.
func testShard(t *testing.T, env []string, suite, shard string, patterns ...string) ([]string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{testShardScript, suite, shard}, patterns...)...) //nolint:gosec // fixed script, arguments of this test
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, stderr.String())
	}
	packages := strings.Fields(string(output))
	for i := range packages {
		packages[i] = strings.TrimPrefix(packages[i], modulePath)
	}
	return packages, nil
}

func modulePackages(t *testing.T, patterns ...string) []string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append([]string{"list"}, patterns...)...) //nolint:gosec // arguments of this test
	cmd.Dir = "../.."
	output, err := cmd.Output()
	require.NoError(t, err)
	packages := strings.Fields(strings.ReplaceAll(string(output), modulePath, ""))
	slices.Sort(packages)
	return packages
}

// A package in no shard would never be tested, and nothing else would show it.
func TestShardsRunEveryPackageOnce(t *testing.T) {
	jobs := moduleShardJobs(t)
	require.Contains(t, jobs, "test")
	matrix := dockerStagesJob(readWorkflowFile(t, "ci.yml"))["strategy"].(map[string]any)["matrix"].(map[string]any)
	var image []string
	for _, entry := range matrix["include"].([]any) {
		if entry := entry.(map[string]any); entry["stage"] == "test" {
			image = append(image, entry["shard"].(string))
		}
	}
	all := []string{"./...", "./" + filepath.ToSlash(filepath.Dir(testShardScript)) + "/testreport"}

	for _, tc := range []struct {
		suite    string
		shards   []string
		patterns []string
		without  string // runs in the shards of the store tests
	}{
		{"race", slices.Collect(maps.Values(jobs)), all[:1], storePackage},
		{"image", image, all, ""},
		{"image", []string{"1/1"}, all, ""},
	} {
		t.Run(fmt.Sprintf("%s in %d", tc.suite, len(tc.shards)), func(t *testing.T) {
			require.NoError(t, completeShards(tc.shards))
			var got []string
			for _, shard := range tc.shards {
				packages, err := testShard(t, nil, tc.suite, shard, tc.patterns...)
				require.NoError(t, err)
				got = append(got, packages...)
			}
			slices.Sort(got)
			want := modulePackages(t, tc.patterns...)
			if tc.without != "" {
				require.Contains(t, want, tc.without)
				want = slices.DeleteFunc(want, func(name string) bool { return name == tc.without })
			}
			require.Equal(t, want, got)
		})
	}
}

// The jobs give go test exactly the packages that the script printed.
func TestShardsGiveTheirPackagesToGoTest(t *testing.T) {
	workflow := readWorkflowFile(t, "ci.yml")
	for id := range moduleShardJobs(t) {
		job := workflowJob(t, workflow, id)
		require.NotContains(t, job, "if", id)
		require.NotContains(t, job, "continue-on-error", id)
		steps := workflowSteps(t, job)
		index := stepIndex(t, steps, func(step map[string]any) bool {
			run, _ := step["run"].(string)
			return strings.Contains(run, testShardScript)
		})
		require.GreaterOrEqual(t, index, 0, id)
		require.NotContains(t, steps[index], "if", id)
		require.NotContains(t, steps[index], "continue-on-error", id)
		require.Equal(t, "bash", steps[index]["shell"], id)
		require.Equal(t, `sh .github/scripts/test-shard.sh race "$MODULE_SHARD" ./... > "$RUNNER_TEMP/packages"
mapfile -t packages < "$RUNNER_TEMP/packages"
go test -race -count=1 -parallel=4 -timeout=10m -json "${packages[@]}" |
  "$RUNNER_TEMP/testreport" -diagnostic-spill -module-cache "$MODULE_CACHE" -build-cache "$BUILD_CACHE" "${packages[@]}" >> "$GITHUB_STEP_SUMMARY"
`, steps[index]["run"], id)
	}

	dockerfile, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	require.Contains(t, string(dockerfile), `FROM base AS test
ARG TEST_SHARD=1/1
COPY . .
RUN sh .github/scripts/test-shard.sh image "$TEST_SHARD" ./... ./.github/scripts/testreport > /tmp/packages
RUN CGO_ENABLED=1 go test -short -count=1 -race $(cat /tmp/packages)
`)
}

func TestShardsPlaceNewPackagesAndRefuseWrongCalls(t *testing.T) {
	dir := t.TempDir()
	list := func(t *testing.T, script string) []string {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\n"+script), 0o700)) //nolint:gosec // the test runs this file
		return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
	}
	module := "[ \"$2\" != -m ] || { echo " + strings.TrimSuffix(modulePath, "/") + "; exit; }\n"
	env := list(t, module+"printf '"+modulePath+"%s\\n' internal/aaa internal/extractor internal/zzz "+storePackage+" test/unit\n")

	first, err := testShard(t, env, "race", "1/2", "./...")
	require.NoError(t, err)
	require.Equal(t, []string{"internal/extractor"}, first, "the slowest package fills a shard")
	second, err := testShard(t, env, "race", "2/2", "./...")
	require.NoError(t, err)
	require.Equal(t, []string{"test/unit", "internal/aaa", "internal/zzz"}, second)

	for _, tc := range []struct{ suite, shard, want string }{
		{"race", "0/2", "not <index>/<count>"},
		{"race", "3/2", "not <index>/<count>"},
		{"race", "", "not <index>/<count>"},
		{"race", "9/9", "no package in shard"},
		{"other", "1/2", "unknown suite"},
	} {
		_, err = testShard(t, env, tc.suite, tc.shard, "./...")
		require.ErrorContains(t, err, tc.want, "%s %s", tc.suite, tc.shard)
	}

	_, err = testShard(t, list(t, module+"echo "+modulePath+"internal/aaa\nexit 1\n"), "race", "1/1", "./...")
	require.Error(t, err, "a failed go list must fail the shard")
}

func TestShardTimesNameExistingPackages(t *testing.T) {
	data, err := os.ReadFile("../../" + testShardTimes)
	require.NoError(t, err)
	packages := modulePackages(t, "./...", "./.github/scripts/testreport")
	row := regexp.MustCompile(`^(\S+) (-|[1-9]\d*) ([1-9]\d*)$`)
	var names, without []string
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		match := row.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		require.NotNil(t, match, "%q is not <package> <race seconds or -> <image seconds>", line)
		require.Contains(t, packages, match[1])
		names = append(names, match[1])
		if match[2] == "-" {
			without = append(without, match[1])
		}
	}
	require.True(t, slices.IsSorted(names), "the rows are in the order of the names")
	require.Len(t, slices.Compact(slices.Clone(names)), len(names), "a package has two rows")
	require.Equal(t, []string{storePackage}, without, "only the store tests have race jobs of their own")
}
