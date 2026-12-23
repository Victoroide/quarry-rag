package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	mainCommit   = "4036a035f3e081052141a9a7b092bd601f283b2d"
	mainHead     = "7e7f394641420fa1bcb5b99052afc6a7c6162792"
	branchCommit = "f7bb3092338e9273adf28d374bac59729da152c8"
	branchHead   = "f074a18a4adf6951e57075512a3b401faaa7ae8a"

	pullRequestCheck = "Review dependency changes"
)

// recordedGH answers "gh api" from files named after the endpoint, with a
// number for each repeated call. The last file repeats. Like gh, it prints the
// body of an error and fails, and returns one page unless asked for all.
const recordedGH = `#!/bin/sh
set -eu
[ "$1" = api ]
slurp=false
paginate=false
for argument; do
  [ "$argument" != --slurp ] || slurp=true
  [ "$argument" != --paginate ] || paginate=true
  endpoint=$argument
done
if [ "$slurp" = true ] && [ "$paginate" = false ]; then
  echo 'the --slurp option requires --paginate' >&2
  exit 1
fi
printf '%s\n' "$*" >> "$RECORDED/calls.log"
name=$(printf %s "${endpoint%%\?*}" | tr / _)
call=$(($(cat "$RECORDED/$name.calls" 2>/dev/null || echo 0) + 1))
echo "$call" > "$RECORDED/$name.calls"
while [ "$call" -gt 1 ] && [ ! -e "$RECORDED/$name.$call" ]; do call=$((call - 1)); done
answer="$RECORDED/$name.$call"
if [ -s "$answer.error" ]; then
  cat "$answer.error"
  echo 'gh: Server Error (HTTP 502)' >&2
  exit 1
fi
if [ ! -e "$answer" ] || [ -e "$answer.error" ]; then
  echo '{"message":"Server Error","status":"502"}'
  echo 'gh: Server Error (HTTP 502)' >&2
  exit 1
fi
if [ "$slurp" = false ] && [ "$(jq -r type "$answer")" = array ]; then
  jq '.[0]' "$answer"
else
  cat "$answer"
fi
`

// releaseAnswers holds the answers of one release, starting from recorded ones.
type releaseAnswers struct {
	t    *testing.T
	dir  string
	root *os.Root
}

type checkRun = map[string]any

func recordedAnswer(t *testing.T, name string) []byte {
	t.Helper()
	root, err := os.OpenRoot("testdata/release")
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	data, err := root.ReadFile(name + ".json")
	require.NoError(t, err)
	return data
}

func recordedChecks(t *testing.T, name string) []checkRun {
	t.Helper()
	data := recordedAnswer(t, name+"-check-runs")
	var pages []struct {
		CheckRuns []checkRun `json:"check_runs"`
	}
	require.NoError(t, json.Unmarshal(data, &pages))
	var runs []checkRun
	for _, page := range pages {
		runs = append(runs, page.CheckRuns...)
	}
	require.NotEmpty(t, runs)
	return runs
}

// newReleaseAnswers also lets the calling test run in parallel.
func newReleaseAnswers(t *testing.T) *releaseAnswers {
	t.Helper()
	_, bashErr := exec.LookPath("bash")
	_, jqErr := exec.LookPath("jq")
	if runtime.GOOS == "windows" || bashErr != nil || jqErr != nil {
		require.NotEqual(t, "true", os.Getenv("GITHUB_ACTIONS"), "hosted runs need bash and jq")
		t.Skip("requires bash and jq")
	}
	t.Parallel()

	a := &releaseAnswers{t: t, dir: t.TempDir()}
	var err error
	a.root, err = os.OpenRoot(a.dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.root.Close()) })
	a.write("gh", []byte(recordedGH), 0o700)
	a.recorded("rules_branches_main", "rules")
	a.contains("main", mainCommit, "behind")
	a.contains("main", branchCommit, "diverged")
	a.contains("release/0.2", branchCommit, "identical")
	a.checks(mainCommit, 1, recordedChecks(t, "main-commit"))
	a.checks(mainHead, 1, recordedChecks(t, "main-head"))
	a.checks(branchCommit, 1, recordedChecks(t, "branch-commit"))
	a.checks(branchHead, 1, recordedChecks(t, "branch-head"))
	a.recorded("commits_"+mainCommit+"_pulls", "main-pulls")
	a.recorded("commits_"+branchCommit+"_pulls", "branch-pulls")
	return a
}

func (a *releaseAnswers) write(name string, data []byte, mode os.FileMode) {
	a.t.Helper()
	require.NoError(a.t, a.root.WriteFile(name, data, mode))
}

func (a *releaseAnswers) answer(endpoint, call string, value any) {
	a.t.Helper()
	data, err := json.Marshal(value)
	require.NoError(a.t, err)
	a.write("repos_owner_project_"+endpoint+"."+call, data, 0o600)
}

func (a *releaseAnswers) recorded(endpoint, name string) {
	a.t.Helper()
	a.write("repos_owner_project_"+endpoint+".1", recordedAnswer(a.t, name), 0o600)
}

func (a *releaseAnswers) contains(branch, commit, status string) {
	a.t.Helper()
	a.answer("compare_refs_heads_"+strings.ReplaceAll(branch, "/", "_")+"..."+commit, "1", map[string]any{"status": status})
}

func checksEndpoint(commit string) string { return "commits_" + commit + "_check-runs" }

// checks stores the runs of one call, one run on each page.
func (a *releaseAnswers) checks(commit string, call int, runs []checkRun) {
	a.t.Helper()
	pages := []map[string]any{{"total_count": len(runs), "check_runs": []checkRun{}}}
	for _, run := range runs {
		pages = append(pages, map[string]any{"total_count": len(runs), "check_runs": []checkRun{run}})
	}
	a.answer(checksEndpoint(commit), strconv.Itoa(call), pages)
}

// fail makes one call of an endpoint an API error.
func (a *releaseAnswers) fail(endpoint, call string) {
	a.t.Helper()
	a.write("repos_owner_project_"+endpoint+"."+call, []byte("{}"), 0o600)
	a.write("repos_owner_project_"+endpoint+"."+call+".error", nil, 0o600)
}

// failAfter makes the first call of an endpoint fail after it printed pages.
func (a *releaseAnswers) failAfter(endpoint string, pages any) {
	a.t.Helper()
	a.answer(endpoint, "1.error", pages)
}

// script runs a release script with the tag and, if set, the commit from env.
func (a *releaseAnswers) script(name string, env ...string) (string, error) {
	a.t.Helper()
	script, err := filepath.Abs("../../.github/scripts/" + name)
	require.NoError(a.t, err)
	cmd := exec.CommandContext(a.t.Context(), "bash", "-c", `"$SCRIPT" owner/project "$TAG" ${COMMIT:+"$COMMIT"}`)
	cmd.Dir = a.dir
	cmd.Env = append(os.Environ(),
		"PATH="+a.dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RECORDED="+a.dir,
		"SCRIPT="+script,
		"COMMIT=",
	)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (a *releaseAnswers) run(tag, commit, wait string) (string, error) {
	a.t.Helper()
	return a.script("check-tagged-commit.sh",
		"TAG="+tag,
		"COMMIT="+commit,
		"PULL_REQUEST_CHECKS="+pullRequestCheck+"\nCheck release archives\n",
		"RELEASE_WAIT_SECONDS="+wait,
		"RELEASE_POLL_SECONDS=0",
	)
}

func (a *releaseAnswers) accepts(tag, commit string) string {
	a.t.Helper()
	out, err := a.run(tag, commit, "30")
	require.NoError(a.t, err, out)
	return out
}

func (a *releaseAnswers) refuses(tag, commit, reason string) {
	a.t.Helper()
	out, err := a.run(tag, commit, "0")
	var exit *exec.ExitError
	require.ErrorAs(a.t, err, &exit, out)
	require.Contains(a.t, out, "release refused: ")
	require.Contains(a.t, out, reason)
}

func (a *releaseAnswers) calls() string {
	a.t.Helper()
	data, err := a.root.ReadFile("calls.log")
	require.NoError(a.t, err)
	return string(data)
}

func withoutCheck(runs []checkRun, name string) []checkRun {
	return slices.DeleteFunc(slices.Clone(runs), func(run checkRun) bool { return run["name"] == name })
}

// withCheck replaces the runs of one check with one run for each result. An
// empty conclusion is a run that has not finished.
func withCheck(runs []checkRun, name string, conclusions ...string) []checkRun {
	runs = withoutCheck(runs, name)
	for index, conclusion := range conclusions {
		run := checkRun{
			"id": index + 1, "name": name, "status": "completed", "conclusion": conclusion,
			"app": map[string]any{"id": 15368}, "check_suite": map[string]any{"id": index + 1},
		}
		if conclusion == "" {
			run["status"], run["conclusion"] = "in_progress", nil
		}
		runs = append(runs, run)
	}
	return runs
}

func TestReleaseAcceptsTestedCommitOfMain(t *testing.T) {
	a := newReleaseAnswers(t)
	out := a.accepts("v0.4.2", mainCommit)
	for _, check := range []string{
		"Lint", "Test with race detection", "Build service and runtime image",
		"Check reachable vulnerabilities", "Analyze Go", pullRequestCheck,
	} {
		require.Contains(t, out, check+": success")
	}
	calls := a.calls()
	require.Contains(t, calls, mainCommit+"/check-runs?filter=latest&per_page=100")
	require.Contains(t, calls, mainHead+"/check-runs?filter=latest&per_page=100")
	require.Contains(t, calls, "compare/refs/heads/main...", "a tag named like a branch must not stand in for it")
	require.NotContains(t, calls, "release/0.4")
}

func TestReleaseAcceptsPreRelease(t *testing.T) {
	newReleaseAnswers(t).accepts("v0.5.0-rc.1", mainCommit)
}

func TestReleaseRefusesUnfinishedOrUnsuccessfulCheck(t *testing.T) {
	for _, target := range []struct{ check, commit, recorded string }{
		{"Lint", mainCommit, "main-commit"},
		{pullRequestCheck, mainHead, "main-head"},
	} {
		t.Run(target.check, func(t *testing.T) {
			type result struct {
				conclusions []string
				reason      string
			}
			cases := map[string]result{
				"missing":                  {nil, "missing"},
				"running":                  {[]string{""}, "running"},
				"failed, then successful":  {[]string{"failure", "success"}, "failure"},
				"successful, then failed":  {[]string{"success", "failure"}, "failure"},
				"successful, then running": {[]string{"success", ""}, "running"},
			}
			var unsuccessful []string
			require.NoError(t, json.Unmarshal(recordedAnswer(t, "unsuccessful-conclusions"), &unsuccessful))
			for _, conclusion := range unsuccessful {
				cases[conclusion] = result{[]string{conclusion}, conclusion}
			}
			for name, tc := range cases {
				t.Run(name, func(t *testing.T) {
					a := newReleaseAnswers(t)
					a.checks(target.commit, 1, withCheck(recordedChecks(t, target.recorded), target.check, tc.conclusions...))
					a.refuses("v0.4.2", mainCommit, target.check+": "+tc.reason)
				})
			}
		})
	}
}

func TestReleaseAcceptsCheckThatSucceededTwice(t *testing.T) {
	a := newReleaseAnswers(t)
	a.checks(mainCommit, 1, withCheck(recordedChecks(t, "main-commit"), "Analyze Go", "success", "success"))
	a.accepts("v0.4.2", mainCommit)
}

func TestReleaseWaitsForChecks(t *testing.T) {
	runs := recordedChecks(t, "main-commit")
	for name, first := range map[string][]checkRun{
		"running":           withCheck(runs, "Lint", ""),
		"not yet created":   withoutCheck(runs, "Test with race detection"),
		"no check runs yet": {},
	} {
		t.Run(name, func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.checks(mainCommit, 1, first)
			a.checks(mainCommit, 2, first)
			a.checks(mainCommit, 3, runs)
			a.accepts("v0.4.2", mainCommit)
			require.Equal(t, 3, strings.Count(a.calls(), mainCommit+"/check-runs"))
		})
	}

	t.Run("pull request not yet listed", func(t *testing.T) {
		a := newReleaseAnswers(t)
		endpoint := "commits_" + mainCommit + "_pulls"
		a.answer(endpoint, "1", []any{[]any{}})
		a.write("repos_owner_project_"+endpoint+".2", recordedAnswer(t, "main-pulls"), 0o600)
		a.accepts("v0.4.2", mainCommit)
	})
	t.Run("check of the pull request running", func(t *testing.T) {
		a := newReleaseAnswers(t)
		head := recordedChecks(t, "main-head")
		a.checks(mainHead, 1, withCheck(head, pullRequestCheck, ""))
		a.checks(mainHead, 2, head)
		a.accepts("v0.4.2", mainCommit)
	})
	t.Run("then fails", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.checks(mainCommit, 1, withCheck(runs, "Lint", ""))
		a.checks(mainCommit, 2, withCheck(runs, "Lint", "failure"))
		out, err := a.run("v0.4.2", mainCommit, "30")
		require.Error(t, err)
		require.Contains(t, out, "Lint: failure")
	})
}

func TestReleaseRefusesAPIErrors(t *testing.T) {
	endpoints := map[string]string{
		"rules":                      "rules_branches_main",
		"comparison with main":       "compare_refs_heads_main..." + mainCommit,
		"checks of the commit":       checksEndpoint(mainCommit),
		"pull request of the commit": "commits_" + mainCommit + "_pulls",
		"checks of the pull request": checksEndpoint(mainHead),
	}
	for name, endpoint := range endpoints {
		t.Run(name, func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.fail(endpoint, "1")
			a.refuses("v0.4.2", mainCommit, "cannot read")
		})
		t.Run(name+" without content", func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.write("repos_owner_project_"+endpoint+".1", nil, 0o600)
			a.refuses("v0.4.2", mainCommit, "cannot read")
		})
	}

	t.Run("while waiting", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.checks(mainCommit, 1, withCheck(recordedChecks(t, "main-commit"), "Lint", ""))
		a.fail(checksEndpoint(mainCommit), "2")
		out, err := a.run("v0.4.2", mainCommit, "30")
		require.Error(t, err)
		require.Contains(t, out, "cannot read")
	})

	t.Run("after the first page", func(t *testing.T) {
		a := newReleaseAnswers(t)
		runs := recordedChecks(t, "main-commit")
		a.failAfter(checksEndpoint(mainCommit), []any{map[string]any{"total_count": len(runs), "check_runs": runs}})
		a.refuses("v0.4.2", mainCommit, "cannot read")
	})

	t.Run("unknown comparison", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.contains("main", mainCommit, "unknown")
		a.refuses("v0.4.2", mainCommit, "unknown")
	})
}

func TestReleaseRefusesWhenMainRequiresNoChecks(t *testing.T) {
	a := newReleaseAnswers(t)
	a.answer("rules_branches_main", "1", []any{[]any{map[string]any{"type": "deletion"}}})
	a.refuses("v0.4.2", mainCommit, "cannot read the checks that main requires")
}

func TestReleaseFollowsRequiredChecksOfMain(t *testing.T) {
	require1 := func(a *releaseAnswers, check map[string]any) {
		a.answer("rules_branches_main", "1", []any{
			[]any{map[string]any{"type": "deletion"}},
			[]any{map[string]any{"type": "required_status_checks", "parameters": map[string]any{
				"required_status_checks": []any{check},
			}}},
		})
	}

	t.Run("a check of pull requests added later", func(t *testing.T) {
		a := newReleaseAnswers(t)
		require1(a, map[string]any{"context": "Check release archives", "integration_id": 15368})
		require.Contains(t, a.accepts("v0.4.2", mainCommit), "Check release archives: success")
	})
	t.Run("a check from another app", func(t *testing.T) {
		a := newReleaseAnswers(t)
		require1(a, map[string]any{"context": "Lint", "integration_id": 1})
		a.refuses("v0.4.2", mainCommit, "Lint: missing")
	})
	t.Run("a check from any app", func(t *testing.T) {
		a := newReleaseAnswers(t)
		require1(a, map[string]any{"context": "Lint"})
		a.accepts("v0.4.2", mainCommit)
	})
}

// A check of the pull request does not replace one that the tagged commit needs.
func TestReleaseChecksTheTaggedCommitItself(t *testing.T) {
	a := newReleaseAnswers(t)
	a.checks(mainCommit, 1, withoutCheck(recordedChecks(t, "main-commit"), "Test with race detection"))
	a.refuses("v0.4.2", mainCommit, "Test with race detection: missing")
}

func TestReleaseNeedsTheMergedPullRequest(t *testing.T) {
	pull := func(base, merged, mergeCommit any) []any {
		return []any{[]any{map[string]any{
			"merged_at": merged, "merge_commit_sha": mergeCommit,
			"base": map[string]any{"ref": base}, "head": map[string]any{"sha": mainHead},
		}}}
	}
	const at = "2026-12-22T19:31:03Z"
	for name, answer := range map[string][]any{
		"none":                {[]any{}},
		"not merged":          pull("main", nil, mainCommit),
		"another base branch": pull("release/0.4", at, mainCommit),
		"another commit":      pull("main", at, branchCommit),
	} {
		t.Run(name, func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.answer("commits_"+mainCommit+"_pulls", "1", answer)
			a.refuses("v0.4.2", mainCommit, pullRequestCheck+": missing")
		})
	}
}

func TestReleaseRefusesCommitOffMain(t *testing.T) {
	for _, status := range []string{"ahead", "diverged"} {
		t.Run(status, func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.contains("main", mainCommit, status)
			a.contains("release/0.4", mainCommit, status)
			a.refuses("v0.4.2", mainCommit, "is neither on main nor on release/0.4")
		})
	}
	t.Run("without a release branch", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.contains("main", mainCommit, "diverged")
		a.refuses("v0.4.2", mainCommit, "is not on main, and release/0.4 does not exist or cannot be read")
	})
}

func TestReleaseBranch(t *testing.T) {
	checked := func(t *testing.T) *releaseAnswers {
		a := newReleaseAnswers(t)
		a.checks(branchCommit, 1, recordedChecks(t, "main-commit"))
		return a
	}
	t.Run("with every check that main requires", func(t *testing.T) {
		a := checked(t)
		require.Contains(t, a.accepts("v0.2.1", branchCommit), "is on release/0.2")
	})
	t.Run("without checks on the commit, as v0.2.1 was", func(t *testing.T) {
		newReleaseAnswers(t).refuses("v0.2.1", branchCommit, "Lint: missing")
	})
	t.Run("with a failed check", func(t *testing.T) {
		a := checked(t)
		a.checks(branchCommit, 1, withCheck(recordedChecks(t, "main-commit"), "Analyze Go", "failure"))
		a.refuses("v0.2.1", branchCommit, "Analyze Go: failure")
	})
	t.Run("of another minor version", func(t *testing.T) {
		a := checked(t)
		a.contains("release/0.5", branchCommit, "diverged")
		a.refuses("v0.5.0", branchCommit, "is neither on main nor on release/0.5")
	})
}

func TestReleaseRefusesInvalidArguments(t *testing.T) {
	a := newReleaseAnswers(t)
	a.refuses("0.4.2", mainCommit, "tag")
	a.refuses("v0.4", mainCommit, "tag")
	a.refuses("v0.4.2garbage", mainCommit, "tag")
	a.refuses("v0.4.2-", mainCommit, "tag")
	a.refuses("v0.4.2", "main", "commit")
}

func TestReleasePublishesOnlyAfterTheCommitCheck(t *testing.T) {
	const gate = "tagged-commit"
	workflow := readWorkflowFile(t, "release.yml")
	require.Equal(t, map[string]any{"contents": "read"}, workflow["permissions"])

	require.Equal(t, map[string]any{"push": map[string]any{"tags": []any{"v*.*.*"}}}, workflow["on"])
	build := map[string]any{"contents": "read", "id-token": "write", "attestations": "write"}
	image := map[string]any{"contents": "read", "id-token": "write", "attestations": "write", "packages": "write"}
	for name, permissions := range map[string]map[string]any{
		gate:         {"contents": "read", "checks": "read", "pull-requests": "read"},
		"archives":   build,
		"image":      image,
		"publish":    {"contents": "write"},
		"image-tags": {"contents": "read", "packages": "write"},
	} {
		require.Equal(t, permissions, workflowJob(t, workflow, name)["permissions"], name)
	}

	job := workflowJob(t, workflow, gate)
	require.NotContains(t, job, "if")
	require.NotContains(t, job, "continue-on-error")
	steps := workflowSteps(t, job)
	index := stepIndex(t, steps, runs(`.github/scripts/check-tagged-commit.sh "$GITHUB_REPOSITORY" "$GITHUB_REF_NAME" "$GITHUB_SHA"`))
	require.Equal(t, 1, index)
	require.Len(t, steps, 2)
	require.NotContains(t, steps[index], "if")
	require.NotContains(t, steps[index], "continue-on-error")
	env := stepEnv(t, steps[index])
	require.Len(t, env, 2)
	require.Equal(t, "${{ github.token }}", env["GH_TOKEN"])
	require.Contains(t, env, "PULL_REQUEST_CHECKS")
	checkout := stepUsing(t, steps, "actions/checkout")
	require.NotContains(t, checkout, "if")
	require.Equal(t, map[string]any{"persist-credentials": false}, stepInputs(t, checkout), "the script comes from the tagged commit")

	jobs, ok := workflow["jobs"].(map[string]any)
	require.True(t, ok)
	require.Len(t, jobs, 5)
	var reaches func(name string) bool
	reaches = func(name string) bool {
		if name == gate {
			return true
		}
		needs, single := workflowJob(t, workflow, name)["needs"].(string)
		if single {
			return reaches(needs)
		}
		list, _ := workflowJob(t, workflow, name)["needs"].([]any)
		return slices.ContainsFunc(list, func(need any) bool { return reaches(need.(string)) })
	}
	for name := range jobs {
		require.True(t, reaches(name), "job %s does not wait for the commit check", name)
		require.NotContains(t, workflowJob(t, workflow, name), "if", "a condition can run job %s after a failed check", name)
		require.NotContains(t, workflowJob(t, workflow, name), "continue-on-error", "job %s hides a failure from the next job", name)
		for _, step := range workflowSteps(t, workflowJob(t, workflow, name)) {
			require.NotContains(t, step, "continue-on-error", "job %s hides the failure of a step", name)
		}
	}
}

// The slowest checks of main took 21 minutes from the push.
func TestReleaseWaitsLongEnough(t *testing.T) {
	script, err := os.ReadFile("../../.github/scripts/check-tagged-commit.sh")
	require.NoError(t, err)
	seconds := func(name string) int {
		match := regexp.MustCompile(name + `:-([0-9]+)\}`).FindSubmatch(script)
		require.NotNil(t, match, name)
		value, err := strconv.Atoi(string(match[1]))
		require.NoError(t, err)
		return value
	}
	wait := seconds("RELEASE_WAIT_SECONDS")
	require.GreaterOrEqual(t, wait, 40*60)
	require.LessOrEqual(t, seconds("RELEASE_POLL_SECONDS"), 2*60)

	minutes, ok := workflowJob(t, readWorkflowFile(t, "release.yml"), "tagged-commit")["timeout-minutes"].(int)
	require.True(t, ok)
	require.Greater(t, minutes*60, wait, "the job must outlast the wait")
}

// workflowEvents returns the triggers and the job names of a workflow.
func workflowEvents(t *testing.T, file string) (triggers map[string]any, names []string) {
	t.Helper()
	workflow := readWorkflowFile(t, file)
	triggers, ok := workflow["on"].(map[string]any)
	require.True(t, ok, "expected named workflow triggers in %s", file)
	jobs, ok := workflow["jobs"].(map[string]any)
	require.True(t, ok)
	for id := range jobs {
		name, _ := workflowJob(t, workflow, id)["name"].(string)
		names = append(names, name)
	}
	return triggers, names
}

func stepEnv(t *testing.T, step map[string]any) map[string]any {
	t.Helper()
	env, ok := step["env"].(map[string]any)
	require.True(t, ok, "expected a step environment")
	return env
}

func requireEveryPullRequest(t *testing.T, triggers map[string]any, file string) {
	t.Helper()
	require.Contains(t, triggers, "pull_request", file)
	require.Nil(t, triggers["pull_request"], "%s must run on pull requests to every branch", file)
}

func listedPullRequestChecks(t *testing.T, file, job string) string {
	t.Helper()
	steps := workflowSteps(t, workflowJob(t, readWorkflowFile(t, file), job))
	index := stepIndex(t, steps, func(step map[string]any) bool { return step["env"] != nil })
	require.GreaterOrEqual(t, index, 0)
	listed, ok := stepEnv(t, steps[index])["PULL_REQUEST_CHECKS"].(string)
	require.True(t, ok)
	return listed
}

// The checks that the release looks up on the pull request are the ones that
// never run on the merged commit.
func TestReleasePullRequestChecksNeverRunOnTheCommit(t *testing.T) {
	listed := listedPullRequestChecks(t, "release.yml", "tagged-commit")
	require.Equal(t, listed, listedPullRequestChecks(t, "release-check.yml", "release-gate"))

	var pullRequestOnly []string
	for _, file := range []string{"dependency-review.yml", "release-check.yml"} {
		triggers, names := workflowEvents(t, file)
		require.Len(t, triggers, 1, file)
		requireEveryPullRequest(t, triggers, file)
		pullRequestOnly = append(pullRequestOnly, names...)
	}
	checks := strings.Split(strings.TrimSpace(listed), "\n")
	require.Equal(t, []string{pullRequestCheck, "Check release archives"}, checks)
	require.Subset(t, pullRequestOnly, checks)
}

func TestReleaseBranchesRunTheChecksOfMain(t *testing.T) {
	branches := map[string]any{"branches": []any{"main", "release/*"}}
	for _, file := range []string{"ci.yml", "codeql.yml"} {
		triggers, _ := workflowEvents(t, file)
		require.Equal(t, branches, triggers["push"], file)
	}
	triggers, _ := workflowEvents(t, "ci.yml")
	requireEveryPullRequest(t, triggers, "ci.yml")
}

// GitHub keeps one waiting run in a concurrency group and cancels the others,
// so commits that share a group can end without any check.
func TestReleaseEveryPushedCommitKeepsItsChecks(t *testing.T) {
	for file, group := range map[string]string{
		"ci.yml":     "${{ github.workflow }}-${{ github.event.pull_request.number || github.sha }}",
		"codeql.yml": "${{ github.workflow }}-${{ github.event_name }}-${{ github.event.pull_request.number || github.sha }}",
	} {
		require.Equal(t, map[string]any{
			"group":              group,
			"cancel-in-progress": "${{ github.event_name == 'pull_request' }}",
		}, readWorkflowFile(t, file)["concurrency"], file)
	}
}

// Pull requests run the scripts with the real API, token and gh, before a tag does.
func TestReleaseScriptsRunOnTheNewestRelease(t *testing.T) {
	job := workflowJob(t, readWorkflowFile(t, "release-check.yml"), "release-gate")
	gate := workflowJob(t, readWorkflowFile(t, "release.yml"), "tagged-commit")
	require.Equal(t, gate["permissions"], job["permissions"])
	steps := workflowSteps(t, job)
	index := stepIndex(t, steps, func(step map[string]any) bool { return step["run"] != nil })
	require.GreaterOrEqual(t, index, 0)
	script, ok := steps[index]["run"].(string)
	require.True(t, ok)
	require.Contains(t, script, `.github/scripts/check-tagged-commit.sh "$GITHUB_REPOSITORY" "$tag" "$commit"`)
	require.Contains(t, script, `.github/scripts/newest-version.sh "$GITHUB_REPOSITORY" "$tag"`)
	require.Contains(t, script, `.github/scripts/image-tags.sh find "$image" "$tag"`)
	require.Contains(t, script, `.github/scripts/image-tags.sh find "$image" "$RELEASE_CHECK_TAG"`)
}
