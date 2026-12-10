package postgres

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// storeShardEnv selects one of several disjoint shards of this package's
// tests, written <index>/<count>. The CI race jobs run one shard each.
const storeShardEnv = "QUARRY_TEST_POSTGRES_STORE_SHARD"

// storeShardListTimeout bounds listing this binary's tests. The -timeout
// alarm only starts with the tests.
const storeShardListTimeout = time.Minute

// selectionFlags name the testing flags that already choose what runs.
var selectionFlags = []string{"test.run", "test.skip", "test.list", "test.bench", "test.fuzz"}

var (
	storeShardSpec = regexp.MustCompile(`^([1-9]\d{0,2})/([1-9]\d{0,2})$`)
	listedTestName = regexp.MustCompile(`^(Test|Fuzz|Example|Benchmark)[\p{L}\p{N}_]*$`)
)

// TestMain applies the shard named by QUARRY_TEST_POSTGRES_STORE_SHARD before
// any test starts. An invalid value fails the binary with status 2.
func TestMain(m *testing.M) {
	flag.Parse()
	if err := applyStoreShard(os.Getenv(storeShardEnv)); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", storeShardEnv, err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func applyStoreShard(spec string) error {
	skip, err := storeShardSkip(spec, explicitSelection(), listStoreTests)
	if err != nil || skip == "" {
		return err
	}
	return flag.Set("test.skip", skip)
}

// explicitSelection reports whether the command line already chose what runs,
// as a test that starts this binary again with -test.run does.
func explicitSelection() bool {
	explicit := false
	flag.Visit(func(f *flag.Flag) { explicit = explicit || slices.Contains(selectionFlags, f.Name) })
	return explicit
}

// storeShardSkip returns the -test.skip pattern that leaves only the shard
// named by spec. An empty spec or an explicit selection leaves every test; the
// spec is validated either way.
func storeShardSkip(spec string, explicit bool, list func() ([]string, error)) (string, error) {
	if spec == "" {
		return "", nil
	}
	index, count, err := parseStoreShard(spec)
	if err != nil {
		return "", err
	}
	if explicit {
		return "", nil
	}
	names, err := list()
	if err != nil {
		return "", err
	}
	var others []string
	for _, name := range names {
		if storeShardOf(name, count) != index {
			others = append(others, regexp.QuoteMeta(name))
		}
	}
	if len(others) == 0 {
		return "", nil
	}
	return "^(" + strings.Join(others, "|") + ")$", nil
}

func parseStoreShard(spec string) (index, count uint32, err error) {
	match := storeShardSpec.FindStringSubmatch(spec)
	if match != nil {
		first, _ := strconv.ParseUint(match[1], 10, 32)
		second, _ := strconv.ParseUint(match[2], 10, 32)
		index, count = uint32(first), uint32(second)
	}
	if match == nil || index > count {
		return 0, 0, fmt.Errorf("%q is not <index>/<count> with 1 <= index <= count <= 999", spec)
	}
	return index, count, nil
}

// storeShardOf assigns a top-level test to a shard from 1 to count by the
// FNV-1a hash of its name, so a test keeps its shard when others change.
func storeShardOf(name string, count uint32) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return h.Sum32()%count + 1
}

func listStoreTests() ([]string, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the test binary: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeShardListTimeout)
	defer cancel()
	return listTestBinary(ctx, executable)
}

// listTestBinary lists the top-level tests of the binary at executable,
// without the shard setting so the listing does not recurse.
func listTestBinary(ctx context.Context, executable string) ([]string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, executable, "-test.list=.")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, storeShardEnv+"=") })
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("list the tests: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return parseTestList(stdout.String())
}

func parseTestList(out string) ([]string, error) {
	var names []string
	for line := range strings.Lines(out) {
		name := strings.TrimRight(line, "\r\n")
		if !listedTestName.MatchString(name) {
			return nil, fmt.Errorf("unexpected test list line %q", name)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, errors.New("the test binary lists no tests")
	}
	return names, nil
}

func TestStoreShardSpec(t *testing.T) {
	valid := []struct {
		spec         string
		index, count uint32
	}{
		{"1/1", 1, 1}, {"1/3", 1, 3}, {"3/3", 3, 3}, {"999/999", 999, 999}, {"10/20", 10, 20},
	}
	for _, tc := range valid {
		t.Run(tc.spec, func(t *testing.T) {
			index, count, err := parseStoreShard(tc.spec)
			require.NoError(t, err)
			require.Equal(t, tc.index, index)
			require.Equal(t, tc.count, count)
		})
	}
	invalid := []string{
		"0/3", "4/3", "3", "3/", "/3", "a/3", "1/b", "1/0", "+1/3", "-1/3", " 1/3", "1/3 ", "1/3/1",
		"01/3", "1/03", "1000/1000", "1/2\n", "١/٣", "",
	}
	for _, spec := range invalid {
		t.Run(fmt.Sprintf("invalid %q", spec), func(t *testing.T) {
			_, _, err := parseStoreShard(spec)
			require.Error(t, err)
			require.ErrorContains(t, err, "<index>/<count>")
		})
	}
}

func failingList(t *testing.T) func() ([]string, error) {
	t.Helper()
	return func() ([]string, error) {
		t.Error("the test list was read")
		return nil, errors.New("unexpected list")
	}
}

func TestStoreShardSkipWithoutSpec(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		skip, err := storeShardSkip("", explicit, failingList(t))
		require.NoError(t, err)
		require.Empty(t, skip)
	}
}

func TestStoreShardSkipKeepsExplicitSelection(t *testing.T) {
	skip, err := storeShardSkip("2/3", true, failingList(t))
	require.NoError(t, err)
	require.Empty(t, skip)

	_, err = storeShardSkip("4/3", true, failingList(t))
	require.ErrorContains(t, err, "<index>/<count>")
}

func TestStoreShardSkipReportsListFailure(t *testing.T) {
	listErr := errors.New("list failed")
	_, err := storeShardSkip("1/3", false, func() ([]string, error) { return nil, listErr })
	require.ErrorIs(t, err, listErr)
}

func TestStoreShardPartitionsEveryName(t *testing.T) {
	names := []string{"FuzzParse", "ExampleClient_Close", "BenchmarkSearch", "Test_underscore", "TestÄrger", "Test"}
	for i := range 200 {
		names = append(names, fmt.Sprintf("TestName%03d", i))
	}
	list := func() ([]string, error) { return names, nil }

	for count := 1; count <= 7; count++ {
		kept := make(map[string]int)
		for index := 1; index <= count; index++ {
			skip, err := storeShardSkip(fmt.Sprintf("%d/%d", index, count), false, list)
			require.NoError(t, err)
			if count == 1 {
				require.Empty(t, skip)
			}
			require.NotContains(t, skip, "/")
			skipped := regexp.MustCompile(`^$`)
			if skip != "" {
				skipped = regexp.MustCompile(skip)
			}
			for _, name := range names {
				if !skipped.MatchString(name) {
					kept[name]++
				}
			}
		}
		for _, name := range names {
			require.Equal(t, 1, kept[name], "%s with %d shards", name, count)
		}
	}

	few := []string{"TestA", "TestB", "TestC"}
	empty := 0
	for index := 1; index <= 7; index++ {
		skip, err := storeShardSkip(fmt.Sprintf("%d/7", index), false, func() ([]string, error) { return few, nil })
		require.NoError(t, err)
		if skip == "" {
			continue
		}
		skipped := regexp.MustCompile(skip)
		if slices.ContainsFunc(few, func(name string) bool { return !skipped.MatchString(name) }) {
			continue
		}
		empty++
	}
	require.Positive(t, empty, "seven shards over three names leave a shard with nothing to run")
}

func TestStoreShardOfIsStable(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ofThree, ofTwo uint32
	}{
		{"TestExactScope", 1, 1},
		{"TestAdmissionLockRollbackDeadline", 2, 2},
		{"TestWriterJournalsSurviveSynchronousPromotion", 3, 1},
	} {
		require.Equal(t, tc.ofThree, storeShardOf(tc.name, 3), tc.name)
		require.Equal(t, tc.ofTwo, storeShardOf(tc.name, 2), tc.name)
		require.Equal(t, uint32(1), storeShardOf(tc.name, 1), tc.name)
	}
}

func TestParseTestList(t *testing.T) {
	for _, out := range []string{"TestA\nFuzzB\nExampleC\n", "TestA\r\nFuzzB\r\nExampleC\r\n", "TestA\nFuzzB\nExampleC"} {
		names, err := parseTestList(out)
		require.NoError(t, err)
		require.Equal(t, []string{"TestA", "FuzzB", "ExampleC"}, names)
	}
	for _, out := range []string{"", "\n", "TestA\n\nTestB\n", "ok  \tgithub.com/x\t0.1s\n", "Test A\n", "TestA extra\n", "Helper\n"} {
		_, err := parseTestList(out)
		require.Error(t, err, "%q", out)
	}
}

func TestStoreShardListsThisBinary(t *testing.T) {
	names, err := listStoreTests()
	require.NoError(t, err)
	require.Contains(t, names, "TestStoreShardListsThisBinary")
	require.Contains(t, names, "FuzzConnectFailureText")
	require.NotContains(t, names, "TestMain")
	require.Len(t, slices.Compact(slices.Sorted(slices.Values(names))), len(names), "a test is listed twice")
}

func TestListTestBinaryStopsWithItsContext(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = listTestBinary(ctx, executable)
	require.ErrorIs(t, err, context.Canceled)
}

func TestStoreShardExplicitRunTarget(t *testing.T) {
	t.Log("selected by -run")
}

// TestStoreShardKeepsExplicitRunInChild starts this binary again with an
// explicit -test.run while the environment names a shard that does not hold the
// target, as the tests that run a helper process do.
func TestStoreShardKeepsExplicitRunInChild(t *testing.T) {
	other := 3 - storeShardOf("TestStoreShardExplicitRunTarget", 2)
	output, err := runTestBinaryAgain(t, fmt.Sprintf("%d/2", other), "-test.run=^TestStoreShardExplicitRunTarget$", "-test.v")
	require.NoError(t, err, "%s", output)
	require.Contains(t, string(output), "--- PASS: TestStoreShardExplicitRunTarget")
}

func TestStoreShardRejectsInvalidSpecInChild(t *testing.T) {
	output, err := runTestBinaryAgain(t, "3/2", "-test.run=^$")
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", output)
	require.Equal(t, 2, exit.ExitCode())
	require.Contains(t, string(output), `QUARRY_TEST_POSTGRES_STORE_SHARD: "3/2" is not <index>/<count>`)
}

// runTestBinaryAgain starts this test binary with the given arguments and shard
// setting under a watchdog, and returns its combined output.
func runTestBinaryAgain(t *testing.T, shard string, args ...string) ([]byte, error) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return runTestBinary(ctx, executable, shard, args)
}

func runTestBinary(ctx context.Context, executable, shard string, args []string) ([]byte, error) {
	var output bytes.Buffer
	cmd := &exec.Cmd{
		Path:      executable,
		Args:      append([]string{executable}, args...),
		Stdout:    &output,
		Stderr:    &output,
		WaitDelay: time.Second,
	}
	cmd.Env = append(cmd.Environ(), storeShardEnv+"="+shard)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stopKill := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stopKill()
	err := cmd.Wait()
	if ctx.Err() != nil {
		return output.Bytes(), fmt.Errorf("test binary stopped by its watchdog: %w", ctx.Err())
	}
	return output.Bytes(), err
}

// TestWorkflowShardsTheStoreTests keeps the CI race jobs a complete partition
// of this package's tests: every job that sets the shard variable names one
// shard of one count, each shard is run once, the module job holds one of them,
// and the required race check waits for all of them.
func TestWorkflowShardsTheStoreTests(t *testing.T) {
	type step struct {
		Env map[string]string `yaml:"env"`
		Run string            `yaml:"run"`
	}
	type job struct {
		Name  string            `yaml:"name"`
		Needs []string          `yaml:"needs"`
		Env   map[string]string `yaml:"env"`
		Steps []step            `yaml:"steps"`
	}
	data, err := os.ReadFile("../../../.github/workflows/ci.yml")
	require.NoError(t, err)
	var workflow struct {
		Jobs map[string]job `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))

	// The variable is job-level in every job because the shard steps are shared.
	for id, j := range workflow.Jobs {
		for i, s := range j.Steps {
			require.NotContains(t, s.Env, storeShardEnv, "%s step %d sets the shard variable; set it on the job", id, i)
		}
	}

	var sharded []string
	for id, j := range workflow.Jobs {
		if _, ok := j.Env[storeShardEnv]; ok {
			sharded = append(sharded, id)
		}
	}
	slices.Sort(sharded)
	require.Contains(t, sharded, "test", "the module race job must set the shard variable or it would run the whole package again")

	var count uint32
	var indices []uint32
	for _, id := range sharded {
		index, n, err := parseStoreShard(workflow.Jobs[id].Env[storeShardEnv])
		require.NoError(t, err, "job %s", id)
		if count == 0 {
			count = n
		}
		require.Equal(t, count, n, "job %s uses a different shard count", id)
		indices = append(indices, index)
	}
	require.GreaterOrEqual(t, count, uint32(2), "the store tests must be split")
	slices.Sort(indices)
	var want []uint32
	for i := uint32(1); i <= count; i++ {
		want = append(want, i)
	}
	require.Equal(t, want, indices, "the sharded jobs must run shards 1 to %d once each", count)

	for _, id := range sharded {
		var suites []string
		for _, s := range workflow.Jobs[id].Steps {
			for line := range strings.Lines(s.Run) {
				command, _, _ := strings.Cut(line, "|")
				fields := strings.Fields(command)
				if len(fields) >= 2 && fields[0] == "go" && fields[1] == "test" && slices.Contains(fields, "-json") {
					suites = append(suites, command)
				}
			}
		}
		require.Len(t, suites, 1, "job %s must have exactly one race suite command", id)
		var packages []string
		for _, field := range strings.Fields(suites[0]) {
			require.NotRegexp(t, `^-{1,2}(test\.)?(run|skip)\b`, field, "job %s selects tests on its command line: %s", id, suites[0])
			if strings.HasPrefix(field, "./") {
				packages = append(packages, field)
			}
		}
		if id == "test" {
			require.Contains(t, packages, "./...", "the module job must keep running every package")
		} else {
			require.Equal(t, []string{"./internal/store/postgres"}, packages, "job %s must run only the store package", id)
		}
	}

	var required []string
	checks := 0
	for _, j := range workflow.Jobs {
		if j.Name == "Test with race detection" {
			checks++
			required = append(required, j.Needs...)
		}
	}
	require.Equal(t, 1, checks, "exactly one job carries the required check name")
	for _, id := range sharded {
		require.Contains(t, required, id, "the required race check must wait for job %s", id)
	}
}
