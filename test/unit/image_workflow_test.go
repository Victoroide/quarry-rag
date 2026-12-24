package unit

import (
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func workflowText(t *testing.T, name string) string {
	t.Helper()
	root, err := os.OpenRoot("../../.github/workflows")
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	data, err := root.ReadFile(name)
	require.NoError(t, err)
	return string(data)
}

func readWorkflowFile(t *testing.T, name string) map[string]any {
	t.Helper()
	var workflow map[string]any
	require.NoError(t, yaml.Load([]byte(workflowText(t, name)), &workflow))
	return workflow
}

func workflowJob(t *testing.T, workflow map[string]any, name string) map[string]any {
	t.Helper()
	jobs, ok := workflow["jobs"].(map[string]any)
	require.True(t, ok, "expected jobs")
	job, ok := jobs[name].(map[string]any)
	require.True(t, ok, "expected job %s", name)
	return job
}

func workflowSteps(t *testing.T, job map[string]any) []map[string]any {
	t.Helper()
	raw, ok := job["steps"].([]any)
	require.True(t, ok, "expected steps")
	steps := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		step, ok := item.(map[string]any)
		require.True(t, ok, "expected a step mapping")
		steps = append(steps, step)
	}
	return steps
}

func stepUsing(t *testing.T, steps []map[string]any, action string) map[string]any {
	t.Helper()
	for _, step := range steps {
		if uses, _ := step["uses"].(string); strings.HasPrefix(uses, action+"@") {
			return step
		}
	}
	require.Failf(t, "step missing", "no step uses %s", action)
	return nil
}

func stepIndex(t *testing.T, steps []map[string]any, match func(map[string]any) bool) int {
	t.Helper()
	for index, step := range steps {
		if match(step) {
			return index
		}
	}
	return -1
}

func runs(command string) func(map[string]any) bool {
	return func(step map[string]any) bool {
		run, _ := step["run"].(string)
		return strings.Contains(run, command)
	}
}

func uses(action string) func(map[string]any) bool {
	return func(step map[string]any) bool {
		value, _ := step["uses"].(string)
		return strings.HasPrefix(value, action+"@")
	}
}

func stepInputs(t *testing.T, step map[string]any) map[string]any {
	t.Helper()
	inputs, ok := step["with"].(map[string]any)
	require.True(t, ok, "expected step inputs")
	return inputs
}

const packagesAnalyzed = "env.PACKAGES_ANALYZED != 'true'"

func TestImageJobCompilesPackagesOnlyOutsideSourceAnalysis(t *testing.T) {
	codeql := readCodeQLWorkflow(t)
	triggers, ok := codeql["on"].(map[string]any)
	require.True(t, ok, "expected named workflow triggers")
	for _, event := range []string{"push", "pull_request"} {
		require.Equal(t, map[string]any{"branches": []any{"main", "release/*"}}, triggers[event], event)
	}

	analysis := workflowSteps(t, workflowJob(t, codeql, "analyze"))
	initialize := stepInputs(t, stepUsing(t, analysis, "github/codeql-action/init"))
	require.Equal(t, "manual", initialize["build-mode"])
	build := stepIndex(t, analysis, runs("go build ./... ./.github/scripts/testreport"))
	require.GreaterOrEqual(t, build, 0, "source analysis must compile every package")
	require.Greater(t, build, stepIndex(t, analysis, uses("github/codeql-action/init")))
	require.Less(t, build, stepIndex(t, analysis, uses("github/codeql-action/analyze")))

	image := workflowJob(t, readWorkflowFile(t, "ci.yml"), "build")
	env, ok := image["env"].(map[string]any)
	require.True(t, ok, "expected job environment")
	require.Equal(t,
		"${{ ((github.event_name == 'push' && github.ref == 'refs/heads/main') || (github.event_name == 'pull_request' && github.base_ref == 'main')) && 'true' || 'false' }}",
		env["PACKAGES_ANALYZED"])

	steps := workflowSteps(t, image)
	hostBuild := stepIndex(t, steps, runs("go build ./... ./.github/scripts/testreport"))
	require.GreaterOrEqual(t, hostBuild, 0, "other events keep the host package build")
	require.Equal(t, packagesAnalyzed, steps[hostBuild]["if"])
	setup := stepIndex(t, steps, uses("actions/setup-go"))
	require.GreaterOrEqual(t, setup, 0)
	require.Less(t, setup, hostBuild)
	require.Equal(t, packagesAnalyzed, steps[setup]["if"])
}

func TestImageJobChecksBothPublishedPlatforms(t *testing.T) {
	steps := workflowSteps(t, workflowJob(t, readWorkflowFile(t, "ci.yml"), "build"))
	build := stepUsing(t, steps, "docker/build-push-action")
	inputs := stepInputs(t, build)
	require.Equal(t, "runtime", inputs["target"])
	require.Equal(t, "linux/amd64,linux/arm64", inputs["platforms"])
	require.NotContains(t, inputs, "push", "pull request images are never published")
	require.Equal(t, "type=oci,dest=${{ runner.temp }}/runtime-image/runtime-image.tar", inputs["outputs"])
	require.NotContains(t, inputs, "cache-from")
	require.NotContains(t, inputs, "cache-to", "stored layers would push the Go build objects out of the hosted cache")

	emulation := stepInputs(t, stepUsing(t, steps, "docker/setup-qemu-action"))
	require.Equal(t, "arm64", emulation["platforms"])
	require.Equal(t, false, emulation["cache-image"], "each pull request and tag would store a copy of the QEMU image, which the action pulls anyway")
	require.Less(t, stepIndex(t, steps, uses("docker/setup-buildx-action")), stepIndex(t, steps, uses("docker/build-push-action")))
	checkArchive := stepIndex(t, steps, runs("--target verify-runtime"))
	require.Greater(t, checkArchive, stepIndex(t, steps, uses("docker/build-push-action")), "the archive is checked after it is built")
	require.Contains(t, steps[checkArchive]["run"], `--build-context "runtime-output=$RUNNER_TEMP/runtime-image"`)

	release := workflowSteps(t, workflowJob(t, readWorkflowFile(t, "release.yml"), "image"))
	published := stepInputs(t, stepUsing(t, release, "docker/build-push-action"))
	require.Equal(t, published["platforms"], inputs["platforms"], "CI checks the platforms the release publishes")
	require.Equal(t, published["target"], inputs["target"])
	require.Equal(t, emulation, stepInputs(t, stepUsing(t, release, "docker/setup-qemu-action")))
}

func TestReleaseImageKeepsTrustedBuildChain(t *testing.T) {
	release := workflowText(t, "release.yml")
	require.NotContains(t, release, "cache-from", "release builds never read a layer cache")
	require.NotContains(t, release, "cache-to")

	workflow := readWorkflowFile(t, "release.yml")
	image := workflowJob(t, workflow, "image")
	require.Equal(t, "archives", image["needs"])
	steps := workflowSteps(t, image)
	build := stepUsing(t, steps, "docker/build-push-action")
	inputs := stepInputs(t, build)
	require.Equal(t, true, inputs["push"])
	require.Equal(t, "mode=max", inputs["provenance"])
	require.Equal(t, true, inputs["sbom"])
	require.Equal(t, "${{ steps.metadata.outputs.tags }}", inputs["tags"])
	require.Greater(t, stepIndex(t, steps, uses("actions/attest-build-provenance")), stepIndex(t, steps, uses("docker/build-push-action")))
	require.Equal(t, []any{"archives", "image"}, workflowJob(t, workflow, "publish")["needs"])
}

var (
	dockerCheckStageRunners = []string{"ubuntu-latest", "ubuntu-24.04-arm"}
	dockerCheckStageWords   = []string{
		"cache-from",
		"cache-to",
		"type=gha",
		"--push",
		"--load",
		"type=registry",
		"type=docker",
		"type=image",
	}
)

// dockerCheckStageFlags is the closed set of arguments the stage build may
// pass between "docker buildx build" and the context. Every other argument is
// rejected, so a flag that skips the build (--check, --call, --print), changes
// its input (--file, another --build-arg, --platform, --secret) or adds an export can
// not be introduced silently.
var dockerCheckStageFlags = map[string]struct {
	value, role string
	inline      bool // also accepted as --flag=value
}{
	"--target":    {value: "$STAGE", role: "target"},
	"--builder":   {value: "$BUILDER", role: "builder"},
	"--build-arg": {value: "TEST_SHARD=$SHARD", role: "shard"},
	"--output":    {value: "type=cacheonly", role: "output", inline: true},
	"-o":          {value: "type=cacheonly", role: "output"},
	"--progress":  {value: "plain", inline: true},
}

func TestDockerCheckStagesBuildInCI(t *testing.T) {
	workflow := readWorkflowFile(t, "ci.yml")
	require.Equal(t, map[string]any{"contents": "read"}, workflow["permissions"])
	stages := dockerStages(t)
	require.NoError(t, validateDockerCheckStagesJob(workflow, stages))
}

func validateDockerCheckStagesJob(workflow map[string]any, dockerfileStages map[string]string) error {
	jobs, ok := workflow["jobs"].(map[string]any)
	if !ok {
		return fmt.Errorf("expected workflow jobs")
	}
	buildJob, ok := jobs["build"].(map[string]any)
	if !ok {
		return fmt.Errorf("expected job build")
	}
	buildCheckoutUses, err := jobActionUses(buildJob, "actions/checkout")
	if err != nil {
		return fmt.Errorf("job build: %w", err)
	}
	buildBuildxUses, err := jobActionUses(buildJob, "docker/setup-buildx-action")
	if err != nil {
		return fmt.Errorf("job build: %w", err)
	}

	job, ok := jobs["docker-stages"].(map[string]any)
	if !ok {
		return fmt.Errorf("expected job docker-stages")
	}
	if _, hasPerms := job["permissions"]; hasPerms {
		return fmt.Errorf("job docker-stages must inherit workflow read-only permissions")
	}
	if keysErr := requireOnlyKeys(job, "job docker-stages", "name", "runs-on", "timeout-minutes", "strategy", "steps"); keysErr != nil {
		return keysErr
	}
	if runsOn, _ := job["runs-on"].(string); runsOn != "${{ matrix.runner }}" {
		return fmt.Errorf("job docker-stages runs-on is %q, want ${{ matrix.runner }}", runsOn)
	}
	timeout, ok := yamlInt(job["timeout-minutes"])
	if !ok || (timeout != 20 && timeout != 30) {
		return fmt.Errorf("job docker-stages timeout-minutes is %v, want 20 or 30", job["timeout-minutes"])
	}

	if matrixErr := validateDockerCheckStagesMatrix(job, dockerfileStages); matrixErr != nil {
		return matrixErr
	}

	steps, err := mapSliceField(job, "steps")
	if err != nil {
		return fmt.Errorf("job docker-stages: %w", err)
	}
	if cacheErr := validateNoCacheOrExport(steps); cacheErr != nil {
		return cacheErr
	}
	if len(steps) != 3 {
		return fmt.Errorf("job docker-stages has %d steps, want 3 (checkout, setup-buildx, run)", len(steps))
	}

	// Step 0: actions/checkout matching job build with persist-credentials: false.
	checkoutStep := steps[0]
	if _, hasRun := checkoutStep["run"]; hasRun {
		return fmt.Errorf("step 0 must be actions/checkout, not a run step")
	}
	if got, _ := checkoutStep["uses"].(string); got != buildCheckoutUses {
		return fmt.Errorf("step 0 uses %q, want %q (matching job build)", got, buildCheckoutUses)
	}
	if keysErr := requireOnlyKeys(checkoutStep, "step 0", "name", "uses", "with"); keysErr != nil {
		return keysErr
	}
	checkoutWith, ok := checkoutStep["with"].(map[string]any)
	if !ok {
		return fmt.Errorf("step 0 missing with inputs")
	}
	if keysErr := requireOnlyKeys(checkoutWith, "step 0 with", "persist-credentials"); keysErr != nil {
		return keysErr
	}
	persistCreds, ok := checkoutWith["persist-credentials"].(bool)
	if !ok || persistCreds {
		return fmt.Errorf("step 0 persist-credentials is %v, want false", checkoutWith["persist-credentials"])
	}

	// Step 1: docker/setup-buildx-action matching job build with id: buildx.
	buildxStep := steps[1]
	if _, hasRun := buildxStep["run"]; hasRun {
		return fmt.Errorf("step 1 must be docker/setup-buildx-action, not a run step")
	}
	if got, _ := buildxStep["uses"].(string); got != buildBuildxUses {
		return fmt.Errorf("step 1 uses %q, want %q (matching job build)", got, buildBuildxUses)
	}
	if id, _ := buildxStep["id"].(string); id != "buildx" {
		return fmt.Errorf("step 1 id is %q, want buildx", id)
	}
	if keysErr := requireOnlyKeys(buildxStep, "step 1", "name", "uses", "id"); keysErr != nil {
		return keysErr
	}

	// Step 2: one run step with STAGE, SHARD and BUILDER env vars and a single buildx command.
	runStep := steps[2]
	if usesVal, _ := runStep["uses"].(string); usesVal != "" {
		return fmt.Errorf("step 2 must be a run step, not uses %q", usesVal)
	}
	if keysErr := requireOnlyKeys(runStep, "step 2", "name", "env", "run"); keysErr != nil {
		return keysErr
	}
	env, ok := runStep["env"].(map[string]any)
	if !ok {
		return fmt.Errorf("step 2 missing env mapping")
	}
	if got, _ := env["STAGE"].(string); got != "${{ matrix.stage }}" {
		return fmt.Errorf("step 2 env.STAGE is %q, want ${{ matrix.stage }}", got)
	}
	if got, _ := env["BUILDER"].(string); got != "${{ steps.buildx.outputs.name }}" {
		return fmt.Errorf("step 2 env.BUILDER is %q, want ${{ steps.buildx.outputs.name }}", got)
	}
	if got, _ := env["SHARD"].(string); got != "${{ matrix.shard }}" {
		return fmt.Errorf("step 2 env.SHARD is %q, want ${{ matrix.shard }}", got)
	}
	if keysErr := requireOnlyKeys(env, "step 2 env", "BUILDER", "STAGE", "SHARD"); keysErr != nil {
		return keysErr
	}
	run, ok := runStep["run"].(string)
	if !ok || strings.TrimSpace(run) == "" {
		return fmt.Errorf("step 2 missing run script")
	}

	return validateDockerCheckStagesCommand(run)
}

func validateDockerCheckStagesMatrix(job map[string]any, dockerfileStages map[string]string) error {
	strategy, ok := job["strategy"].(map[string]any)
	if !ok {
		return fmt.Errorf("job docker-stages missing strategy")
	}
	if keysErr := requireOnlyKeys(strategy, "job docker-stages strategy", "fail-fast", "matrix"); keysErr != nil {
		return keysErr
	}
	failFast, ok := strategy["fail-fast"].(bool)
	if !ok || failFast {
		return fmt.Errorf("job docker-stages strategy.fail-fast is %v, want false", strategy["fail-fast"])
	}
	matrix, ok := strategy["matrix"].(map[string]any)
	if !ok {
		return fmt.Errorf("job docker-stages strategy missing matrix")
	}
	if len(matrix) != 1 {
		return fmt.Errorf("job docker-stages matrix must define only include, got %d keys", len(matrix))
	}
	entries, err := mapSliceField(matrix, "include")
	if err != nil {
		return fmt.Errorf("job docker-stages matrix: %w", err)
	}

	shards := make(map[string][]string)
	for i, entry := range entries {
		if keysErr := requireOnlyKeys(entry, fmt.Sprintf("matrix include entry %d", i), "stage", "shard", "runner"); keysErr != nil {
			return keysErr
		}
		stage, _ := entry["stage"].(string)
		if stage == "" {
			return fmt.Errorf("matrix include entry %d missing stage", i)
		}
		shard, _ := entry["shard"].(string)
		if slices.Contains(shards[stage], shard) {
			return fmt.Errorf("matrix include duplicates stage %q shard %q", stage, shard)
		}
		shards[stage] = append(shards[stage], shard)

		runner, _ := entry["runner"].(string)
		if !slices.Contains(dockerCheckStageRunners, runner) {
			return fmt.Errorf("matrix include stage %q runner is %q, want one of %v", stage, runner, dockerCheckStageRunners)
		}
		if _, exists := dockerfileStages[stage]; !exists {
			return fmt.Errorf("matrix include stage %q does not exist in Dockerfile", stage)
		}
	}
	if stages := slices.Sorted(maps.Keys(shards)); !slices.Equal(stages, []string{"lint", "test"}) {
		return fmt.Errorf("matrix include stages are %v, want [lint test]", stages)
	}
	if !slices.Equal(shards["lint"], []string{"1/1"}) {
		return fmt.Errorf("matrix include stage lint has shards %v, want [1/1]", shards["lint"])
	}
	if err := completeShards(shards["test"]); err != nil {
		return fmt.Errorf("matrix include stage test: %w", err)
	}
	return nil
}

func validateNoCacheOrExport(steps []map[string]any) error {
	for i, step := range steps {
		if usesVal, _ := step["uses"].(string); usesVal != "" {
			lower := strings.ToLower(strings.TrimSpace(usesVal))
			if lower == "actions/cache" ||
				strings.HasPrefix(lower, "actions/cache@") ||
				strings.HasPrefix(lower, "actions/cache/") ||
				lower == "docker/setup-qemu-action" ||
				strings.HasPrefix(lower, "docker/setup-qemu-action@") {
				return fmt.Errorf("step %d uses forbidden action %q", i, usesVal)
			}
		}
		if withVal, ok := step["with"]; ok {
			if bad := findForbiddenToken(withVal); bad != "" {
				return fmt.Errorf("step %d with inputs contain forbidden token %q", i, bad)
			}
		}
		if envVal, ok := step["env"]; ok {
			if bad := findForbiddenToken(envVal); bad != "" {
				return fmt.Errorf("step %d env contains forbidden token %q", i, bad)
			}
		}
		if run, ok := step["run"].(string); ok {
			for _, cmd := range gatePatterns(run) {
				for _, word := range cmd {
					if bad := matchForbiddenWord(word); bad != "" {
						return fmt.Errorf("step %d run word %q contains forbidden token %q", i, word, bad)
					}
				}
			}
		}
	}
	return nil
}

func validateDockerCheckStagesCommand(run string) error {
	commands := gatePatterns(run)
	if len(commands) != 1 {
		return fmt.Errorf("run script yields %d commands, want 1", len(commands))
	}
	words := commands[0]
	if len(words) < 4 || words[0] != "docker" || words[1] != "buildx" || words[2] != "build" {
		return fmt.Errorf("command must start with docker buildx build, got %v", words)
	}
	if words[len(words)-1] != "." {
		return fmt.Errorf("command must end with '.', got %q", words[len(words)-1])
	}

	args := words[3 : len(words)-1]
	var gotTarget, gotBuilder, gotShard, gotOutput bool
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		if !strings.HasPrefix(name, "-") {
			return fmt.Errorf("unexpected argument %q", args[i])
		}
		want, known := dockerCheckStageFlags[name]
		if !known {
			return fmt.Errorf("unexpected argument %q", args[i])
		}
		if hasValue && !want.inline {
			return fmt.Errorf("%s must be followed by %s, got %q", name, want.value, args[i])
		}
		if !hasValue {
			if i+1 >= len(args) {
				return fmt.Errorf("%s missing value", name)
			}
			i++
			value = args[i]
		}
		if value != want.value {
			return fmt.Errorf("%s value is %q, want %s", name, value, want.value)
		}
		switch want.role {
		case "target":
			gotTarget = true
		case "builder":
			gotBuilder = true
		case "shard":
			gotShard = true
		case "output":
			gotOutput = true
		}
	}
	if !gotTarget {
		return fmt.Errorf("command missing --target $STAGE")
	}
	if !gotShard {
		return fmt.Errorf("command missing --build-arg TEST_SHARD=$SHARD")
	}
	if !gotOutput {
		return fmt.Errorf("command missing --output type=cacheonly")
	}
	if !gotBuilder {
		return fmt.Errorf("command missing --builder $BUILDER")
	}
	return nil
}

// requireOnlyKeys rejects every key of m that is not allowed. The workflow
// guard is closed-world: a key it does not know (if, continue-on-error, needs,
// env, shell, timeout-minutes) can change whether the job gates the merge.
func requireOnlyKeys(m map[string]any, label string, allowed ...string) error {
	var extra []string
	for key := range m {
		if !slices.Contains(allowed, key) {
			extra = append(extra, key)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	slices.Sort(extra)
	return fmt.Errorf("%s has unexpected key %q, allowed keys are %v", label, extra[0], allowed)
}

func jobActionUses(job map[string]any, action string) (string, error) {
	steps, err := mapSliceField(job, "steps")
	if err != nil {
		return "", err
	}
	prefix := action + "@"
	for _, step := range steps {
		if usesVal, _ := step["uses"].(string); strings.HasPrefix(usesVal, prefix) {
			return usesVal, nil
		}
	}
	return "", fmt.Errorf("no step uses %s", action)
}

func mapSliceField(m map[string]any, key string) ([]map[string]any, error) {
	raw, ok := m[key].([]any)
	if !ok {
		return nil, fmt.Errorf("expected %s list", key)
	}
	out := make([]map[string]any, 0, len(raw))
	for i, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s[%d] is not a mapping", key, i)
		}
		out = append(out, entry)
	}
	return out, nil
}

func yamlInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case uint64:
		if v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	default:
		return 0, false
	}
}

func matchForbiddenWord(text string) string {
	lower := strings.ToLower(text)
	for _, forbidden := range dockerCheckStageWords {
		if strings.Contains(lower, forbidden) {
			return forbidden
		}
	}
	return ""
}

func findForbiddenToken(value any) string {
	switch v := value.(type) {
	case string:
		return matchForbiddenWord(v)
	case map[string]any:
		for k, item := range v {
			if bad := matchForbiddenWord(k); bad != "" {
				return bad
			}
			if bad := findForbiddenToken(item); bad != "" {
				return bad
			}
		}
	case []any:
		for _, item := range v {
			if bad := findForbiddenToken(item); bad != "" {
				return bad
			}
		}
	case nil:
		return ""
	default:
		return matchForbiddenWord(fmt.Sprint(v))
	}
	return ""
}

func TestValidateDockerCheckStagesJob(t *testing.T) {
	baseWorkflow := func() map[string]any {
		return map[string]any{
			"jobs": map[string]any{
				"build": map[string]any{
					"steps": []any{
						map[string]any{"uses": "actions/checkout@sha-checkout"},
						map[string]any{"uses": "docker/setup-buildx-action@sha-buildx"},
					},
				},
				"docker-stages": map[string]any{
					"runs-on":         "${{ matrix.runner }}",
					"timeout-minutes": 20,
					"strategy": map[string]any{
						"fail-fast": false,
						"matrix": map[string]any{
							"include": []any{
								map[string]any{"stage": "test", "shard": "1/2", "runner": "ubuntu-latest"},
								map[string]any{"stage": "test", "shard": "2/2", "runner": "ubuntu-latest"},
								map[string]any{"stage": "lint", "shard": "1/1", "runner": "ubuntu-latest"},
							},
						},
					},
					"steps": []any{
						map[string]any{
							"uses": "actions/checkout@sha-checkout",
							"with": map[string]any{"persist-credentials": false},
						},
						map[string]any{
							"uses": "docker/setup-buildx-action@sha-buildx",
							"id":   "buildx",
						},
						map[string]any{
							"name": "Build the stage",
							"env": map[string]any{
								"BUILDER": "${{ steps.buildx.outputs.name }}",
								"STAGE":   "${{ matrix.stage }}",
								"SHARD":   "${{ matrix.shard }}",
							},
							"run": `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --progress plain .`,
						},
					},
				},
			},
		}
	}
	stages := map[string]string{"base": "", "test": "", "lint": ""}

	t.Run("valid default config", func(t *testing.T) {
		require.NoError(t, validateDockerCheckStagesJob(baseWorkflow(), stages))
	})

	t.Run("valid fallback runner timeout and equals output", func(t *testing.T) {
		wf := baseWorkflow()
		job := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)
		job["timeout-minutes"] = 30
		job["strategy"].(map[string]any)["matrix"].(map[string]any)["include"] = []any{
			map[string]any{"stage": "lint", "shard": "1/1", "runner": "ubuntu-latest"},
			map[string]any{"stage": "test", "shard": "1/1", "runner": "ubuntu-24.04-arm"},
		}
		job["steps"].([]any)[2].(map[string]any)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output=type=cacheonly .`
		require.NoError(t, validateDockerCheckStagesJob(wf, stages))
	})

	for _, run := range []string{
		`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" -o type=cacheonly .`,
		`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --progress=plain .`,
		`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output=type=cacheonly .`,
	} {
		t.Run("valid command "+run, func(t *testing.T) {
			wf := baseWorkflow()
			dockerStagesStep(wf, 2)["run"] = run
			require.NoError(t, validateDockerCheckStagesJob(wf, stages))
		})
	}

	cases := []struct {
		name    string
		mutate  func(wf map[string]any, st map[string]string)
		wantErr string
	}{
		{
			name: "missing docker-stages job",
			mutate: func(wf map[string]any, _ map[string]string) {
				delete(wf["jobs"].(map[string]any), "docker-stages")
			},
			wantErr: "expected job docker-stages",
		},
		{
			name: "job overrides workflow permissions",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["permissions"] = map[string]any{"contents": "write"}
			},
			wantErr: "read-only permissions",
		},
		{
			name: "hardcoded runs-on",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["runs-on"] = "ubuntu-latest"
			},
			wantErr: "runs-on",
		},
		{
			name: "timeout outside allowed values",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["timeout-minutes"] = 15
			},
			wantErr: "timeout-minutes",
		},
		{
			name: "fail-fast enabled",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["strategy"].(map[string]any)["fail-fast"] = true
			},
			wantErr: "fail-fast",
		},
		{
			name: "stage missing from Dockerfile",
			mutate: func(_ map[string]any, st map[string]string) {
				delete(st, "lint")
			},
			wantErr: "does not exist in Dockerfile",
		},
		{
			name: "extra third stage in matrix",
			mutate: func(wf map[string]any, st map[string]string) {
				st["extra"] = ""
				mat := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"] = append(mat["include"].([]any), map[string]any{"stage": "extra", "shard": "1/1", "runner": "ubuntu-latest"})
			},
			wantErr: "want [lint test]",
		},
		{
			name: "duplicate stage in matrix",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"] = []any{
					map[string]any{"stage": "test", "shard": "1/2", "runner": "ubuntu-latest"},
					map[string]any{"stage": "test", "shard": "1/2", "runner": "ubuntu-latest"},
				}
			},
			wantErr: "duplicates stage",
		},
		{
			name: "shard of the test stage missing",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := dockerStagesJob(wf)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"] = mat["include"].([]any)[1:]
			},
			wantErr: "shards are [2/2], want shards 1 to 1 once each",
		},
		{
			name: "shards of the test stage with different counts",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := dockerStagesJob(wf)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"].([]any)[1].(map[string]any)["shard"] = "2/3"
			},
			wantErr: "want shards 1 to 2 once each",
		},
		{
			name: "part of the lint stage",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := dockerStagesJob(wf)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"].([]any)[2].(map[string]any)["shard"] = "1/2"
			},
			wantErr: "want [1/1]",
		},
		{
			name: "missing SHARD env",
			mutate: func(wf map[string]any, _ map[string]string) {
				delete(dockerStagesStep(wf, 2)["env"].(map[string]any), "SHARD")
			},
			wantErr: "env.SHARD",
		},
		{
			name: "shard not passed to the build",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=cacheonly .`
			},
			wantErr: "missing --build-arg",
		},
		{
			name: "unsupported runner",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"].([]any)[0].(map[string]any)["runner"] = "macos-latest"
			},
			wantErr: "runner",
		},
		{
			name: "checkout pin drifted from job build",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[0].(map[string]any)["uses"] = "actions/checkout@other"
			},
			wantErr: "matching job build",
		},
		{
			name: "buildx pin drifted from job build",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[1].(map[string]any)["uses"] = "docker/setup-buildx-action@other"
			},
			wantErr: "matching job build",
		},
		{
			name: "persist-credentials true",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[0].(map[string]any)["with"].(map[string]any)["persist-credentials"] = true
			},
			wantErr: "persist-credentials",
		},
		{
			name: "buildx id missing",
			mutate: func(wf map[string]any, _ map[string]string) {
				delete(wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[1].(map[string]any), "id")
			},
			wantErr: "want buildx",
		},
		{
			name: "matrix expression interpolated directly in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "${{ matrix.stage }}" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly .`
			},
			wantErr: "want $STAGE",
		},
		{
			name: "missing STAGE env",
			mutate: func(wf map[string]any, _ map[string]string) {
				delete(wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["env"].(map[string]any), "STAGE")
			},
			wantErr: "env.STAGE",
		},
		{
			name: "missing BUILDER env",
			mutate: func(wf map[string]any, _ map[string]string) {
				delete(wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["env"].(map[string]any), "BUILDER")
			},
			wantErr: "env.BUILDER",
		},
		{
			name: "actions/cache step added",
			mutate: func(wf map[string]any, _ map[string]string) {
				job := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)
				job["steps"] = append(job["steps"].([]any), map[string]any{"uses": "actions/cache/restore@sha"})
			},
			wantErr: "forbidden action",
		},
		{
			name: "qemu step added",
			mutate: func(wf map[string]any, _ map[string]string) {
				job := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)
				job["steps"] = append(job["steps"].([]any), map[string]any{"uses": "docker/setup-qemu-action@sha"})
			},
			wantErr: "forbidden action",
		},
		{
			name: "cache-from flag in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --cache-from type=gha --output type=cacheonly .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "push flag in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --push .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "load flag in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --load .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "type=docker export in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=docker .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "cache-to in with inputs",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[1].(map[string]any)["with"] = map[string]any{"cache-to": "type=gha"}
			},
			wantErr: "forbidden token",
		},
		{
			name: "multiple commands in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`echo ok && docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly .`
			},
			wantErr: "yields 2 commands",
		},
		{
			name: "command does not end with dot",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly ./sub`
			},
			wantErr: "must end with '.'",
		},
		{
			name: "job continue-on-error",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["continue-on-error"] = true
			},
			wantErr: `unexpected key "continue-on-error"`,
		},
		{
			name: "job if condition",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["if"] = "github.event_name == 'push'"
			},
			wantErr: `unexpected key "if"`,
		},
		{
			name: "job needs another job",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["needs"] = "test"
			},
			wantErr: `unexpected key "needs"`,
		},
		{
			name: "job env mapping",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["env"] = map[string]any{"DOCKER_BUILDKIT": "0"}
			},
			wantErr: `unexpected key "env"`,
		},
		{
			name: "job container",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["container"] = "alpine"
			},
			wantErr: `unexpected key "container"`,
		},
		{
			name: "job default shell",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["defaults"] = map[string]any{"run": map[string]any{"shell": "true {0}"}}
			},
			wantErr: `unexpected key "defaults"`,
		},
		{
			name: "strategy max-parallel",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesJob(wf)["strategy"].(map[string]any)["max-parallel"] = 1
			},
			wantErr: `unexpected key "max-parallel"`,
		},
		{
			name: "matrix include entry with extra key",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := dockerStagesJob(wf)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"].([]any)[0].(map[string]any)["context"] = "sub"
			},
			wantErr: `unexpected key "context"`,
		},
		{
			name: "checkout ref input",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 0)["with"].(map[string]any)["ref"] = "main"
			},
			wantErr: `unexpected key "ref"`,
		},
		{
			name: "checkout repository input",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 0)["with"].(map[string]any)["repository"] = "other/repo"
			},
			wantErr: `unexpected key "repository"`,
		},
		{
			name: "checkout if condition",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 0)["if"] = "false"
			},
			wantErr: `unexpected key "if"`,
		},
		{
			name: "buildx driver input",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 1)["with"] = map[string]any{"driver": "docker"}
			},
			wantErr: `unexpected key "with"`,
		},
		{
			name: "buildx continue-on-error",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 1)["continue-on-error"] = true
			},
			wantErr: `unexpected key "continue-on-error"`,
		},
		{
			name: "run step if false",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["if"] = false
			},
			wantErr: `unexpected key "if"`,
		},
		{
			name: "run step continue-on-error",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["continue-on-error"] = true
			},
			wantErr: `unexpected key "continue-on-error"`,
		},
		{
			name: "run step shell",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["shell"] = "true {0}"
			},
			wantErr: `unexpected key "shell"`,
		},
		{
			name: "run step timeout",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["timeout-minutes"] = 1
			},
			wantErr: `unexpected key "timeout-minutes"`,
		},
		{
			name: "run step working directory",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["working-directory"] = "sub"
			},
			wantErr: `unexpected key "working-directory"`,
		},
		{
			name: "run step extra env key",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["env"].(map[string]any)["BUILDX_BUILDER"] = "default"
			},
			wantErr: `unexpected key "BUILDX_BUILDER"`,
		},
		{
			name: "target with equals",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target=lint --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly .`
			},
			wantErr: "--target must be followed by $STAGE",
		},
		{
			name: "check flag",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --check .`
			},
			wantErr: `unexpected argument "--check"`,
		},
		{
			name: "call flag with equals",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --call=check .`
			},
			wantErr: `unexpected argument "--call=check"`,
		},
		{
			name: "call flag with separate value",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --call outline .`
			},
			wantErr: `unexpected argument "--call"`,
		},
		{
			name: "print flag",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --print .`
			},
			wantErr: `unexpected argument "--print"`,
		},
		{
			name: "file flag",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly -f Dockerfile.other .`
			},
			wantErr: `unexpected argument "-f"`,
		},
		{
			name: "file flag with equals",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --file=Dockerfile.other .`
			},
			wantErr: `unexpected argument "--file=Dockerfile.other"`,
		},
		{
			name: "build-arg flag",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --build-arg X=1 .`
			},
			wantErr: `--build-arg value is "X=1", want TEST_SHARD=$SHARD`,
		},
		{
			name: "platform flag",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --platform linux/arm64 .`
			},
			wantErr: `unexpected argument "--platform"`,
		},
		{
			name: "secret flag",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --secret id=x .`
			},
			wantErr: `unexpected argument "--secret"`,
		},
		{
			name: "extra positional argument",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly extra .`
			},
			wantErr: `unexpected argument "extra"`,
		},
		{
			name: "progress value other than plain",
			mutate: func(wf map[string]any, _ map[string]string) {
				dockerStagesStep(wf, 2)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --build-arg "TEST_SHARD=$SHARD" --output type=cacheonly --progress=tty .`
			},
			wantErr: `--progress value is "tty", want plain`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wf := baseWorkflow()
			st := map[string]string{"base": "", "test": "", "lint": ""}
			tc.mutate(wf, st)
			err := validateDockerCheckStagesJob(wf, st)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func dockerStagesJob(workflow map[string]any) map[string]any {
	return workflow["jobs"].(map[string]any)["docker-stages"].(map[string]any)
}

func dockerStagesStep(workflow map[string]any, index int) map[string]any {
	return dockerStagesJob(workflow)["steps"].([]any)[index].(map[string]any)
}
