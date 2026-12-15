package unit

import (
	"fmt"
	"math"
	"os"
	"path"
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
		require.Equal(t, map[string]any{"branches": []any{"main"}}, triggers[event], event)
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
	require.Equal(t, "type=gha,scope=ci-runtime", inputs["cache-from"])
	require.Equal(t, "${{ github.event_name == 'push' && 'type=gha,mode=max,scope=ci-runtime' || '' }}", inputs["cache-to"])

	emulation := stepInputs(t, stepUsing(t, steps, "docker/setup-qemu-action"))
	require.Equal(t, "arm64", emulation["platforms"])
	require.Less(t, stepIndex(t, steps, uses("docker/setup-buildx-action")), stepIndex(t, steps, uses("docker/build-push-action")))
	checkArchive := stepIndex(t, steps, runs("--target verify-runtime"))
	require.Greater(t, checkArchive, stepIndex(t, steps, uses("docker/build-push-action")), "the archive is checked after it is built")
	require.Contains(t, steps[checkArchive]["run"], `--build-context "runtime-output=$RUNNER_TEMP/runtime-image"`)

	release := workflowSteps(t, workflowJob(t, readWorkflowFile(t, "release.yml"), "image"))
	published := stepInputs(t, stepUsing(t, release, "docker/build-push-action"))
	require.Equal(t, published["platforms"], inputs["platforms"], "CI checks the platforms the release publishes")
	require.Equal(t, published["target"], inputs["target"])
}

func TestReleaseImageKeepsTrustedBuildChain(t *testing.T) {
	release := workflowText(t, "release.yml")
	require.NotContains(t, release, "ci-runtime", "release builds never read the pull request layer cache")
	require.NotContains(t, release, "cache-from")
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
	checkoutWith, ok := checkoutStep["with"].(map[string]any)
	if !ok {
		return fmt.Errorf("step 0 missing with inputs")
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

	// Step 2: one run step with STAGE and BUILDER env vars and a single buildx command.
	runStep := steps[2]
	if usesVal, _ := runStep["uses"].(string); usesVal != "" {
		return fmt.Errorf("step 2 must be a run step, not uses %q", usesVal)
	}
	if wd, _ := runStep["working-directory"].(string); strings.TrimSpace(wd) != "" && path.Clean(strings.TrimSpace(wd)) != "." {
		return fmt.Errorf("step 2 working-directory is %q, want repository root", wd)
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

	seen := make(map[string]bool, len(entries))
	var stages []string
	for i, entry := range entries {
		stage, _ := entry["stage"].(string)
		if stage == "" {
			return fmt.Errorf("matrix include entry %d missing stage", i)
		}
		if seen[stage] {
			return fmt.Errorf("matrix include duplicates stage %q", stage)
		}
		seen[stage] = true
		stages = append(stages, stage)

		runner, _ := entry["runner"].(string)
		if !slices.Contains(dockerCheckStageRunners, runner) {
			return fmt.Errorf("matrix include stage %q runner is %q, want one of %v", stage, runner, dockerCheckStageRunners)
		}
		if _, exists := dockerfileStages[stage]; !exists {
			return fmt.Errorf("matrix include stage %q does not exist in Dockerfile", stage)
		}
	}
	slices.Sort(stages)
	if !slices.Equal(stages, []string{"lint", "test"}) {
		return fmt.Errorf("matrix include stages are %v, want [lint test]", stages)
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
	var gotTarget, gotBuilder, gotOutput bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--target":
			if i+1 >= len(args) {
				return fmt.Errorf("--target missing value")
			}
			i++
			if args[i] != "$STAGE" {
				return fmt.Errorf("--target value is %q, want $STAGE", args[i])
			}
			gotTarget = true
		case strings.HasPrefix(arg, "--target="):
			return fmt.Errorf("--target must be followed by $STAGE, got %q", arg)
		case arg == "--builder":
			if i+1 >= len(args) {
				return fmt.Errorf("--builder missing value")
			}
			i++
			if args[i] != "$BUILDER" {
				return fmt.Errorf("--builder value is %q, want $BUILDER", args[i])
			}
			gotBuilder = true
		case strings.HasPrefix(arg, "--builder="):
			return fmt.Errorf("--builder must be followed by $BUILDER, got %q", arg)
		case arg == "--output" || arg == "-o":
			if i+1 >= len(args) {
				return fmt.Errorf("%s missing value", arg)
			}
			i++
			if args[i] != "type=cacheonly" {
				return fmt.Errorf("%s value is %q, want type=cacheonly", arg, args[i])
			}
			if arg == "--output" {
				gotOutput = true
			}
		case strings.HasPrefix(arg, "--output="):
			if val := strings.TrimPrefix(arg, "--output="); val != "type=cacheonly" {
				return fmt.Errorf("--output value is %q, want type=cacheonly", val)
			}
			gotOutput = true
		case strings.HasPrefix(arg, "-o="):
			if val := strings.TrimPrefix(arg, "-o="); val != "type=cacheonly" {
				return fmt.Errorf("-o value is %q, want type=cacheonly", val)
			}
		}
	}
	if !gotTarget {
		return fmt.Errorf("command missing --target $STAGE")
	}
	if !gotOutput {
		return fmt.Errorf("command missing --output type=cacheonly")
	}
	if !gotBuilder {
		return fmt.Errorf("command missing --builder $BUILDER")
	}
	return nil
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
								map[string]any{"stage": "test", "runner": "ubuntu-latest"},
								map[string]any{"stage": "lint", "runner": "ubuntu-latest"},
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
							},
							"run": `docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=cacheonly --progress plain .`,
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
			map[string]any{"stage": "lint", "runner": "ubuntu-latest"},
			map[string]any{"stage": "test", "runner": "ubuntu-24.04-arm"},
		}
		job["steps"].([]any)[2].(map[string]any)["run"] = `docker buildx build --builder "$BUILDER" --target "$STAGE" --output=type=cacheonly .`
		require.NoError(t, validateDockerCheckStagesJob(wf, stages))
	})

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
				mat["include"] = append(mat["include"].([]any), map[string]any{"stage": "extra", "runner": "ubuntu-latest"})
			},
			wantErr: "want [lint test]",
		},
		{
			name: "duplicate stage in matrix",
			mutate: func(wf map[string]any, _ map[string]string) {
				mat := wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["strategy"].(map[string]any)["matrix"].(map[string]any)
				mat["include"] = []any{
					map[string]any{"stage": "test", "runner": "ubuntu-latest"},
					map[string]any{"stage": "test", "runner": "ubuntu-latest"},
				}
			},
			wantErr: "duplicates stage",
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
					`docker buildx build --builder "$BUILDER" --target "${{ matrix.stage }}" --output type=cacheonly .`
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
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --cache-from type=gha --output type=cacheonly .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "push flag in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=cacheonly --push .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "load flag in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=cacheonly --load .`
			},
			wantErr: "forbidden token",
		},
		{
			name: "type=docker export in run",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=docker .`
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
					`echo ok && docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=cacheonly .`
			},
			wantErr: "yields 2 commands",
		},
		{
			name: "command does not end with dot",
			mutate: func(wf map[string]any, _ map[string]string) {
				wf["jobs"].(map[string]any)["docker-stages"].(map[string]any)["steps"].([]any)[2].(map[string]any)["run"] =
					`docker buildx build --builder "$BUILDER" --target "$STAGE" --output type=cacheonly ./sub`
			},
			wantErr: "must end with '.'",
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
