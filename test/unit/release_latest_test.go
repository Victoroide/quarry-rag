package unit

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func publishedReleases() []any {
	release := func(tag string, draft, prerelease bool) any {
		return map[string]any{"tag_name": tag, "draft": draft, "prerelease": prerelease}
	}
	return []any{
		[]any{release("v0.2.1", false, false), release("v0.9.0", true, false), release("v0.8.0", false, true)},
		[]any{release("v0.4.10", false, false), release("v0.4.9", false, false), release("nightly", false, false)},
	}
}

func newestVersion(a *releaseAnswers, tag string) (string, error) {
	a.t.Helper()
	return a.script("newest-version.sh", "TAG="+tag)
}

func TestReleaseNewestVersion(t *testing.T) {
	for tag, newest := range map[string]string{
		"v0.4.11":     "true",
		"v0.5.0":      "true",
		"v0.10.0":     "true",
		"v0.4.10":     "true", // the release job runs again
		"v0.4.9":      "false",
		"v0.2.2":      "false",
		"v0.5.0-rc.1": "false",
	} {
		t.Run(tag, func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.answer("releases", "1", publishedReleases())
			out, err := newestVersion(a, tag)
			require.NoError(t, err, out)
			require.Equal(t, newest+"\n", out)
		})
	}

	t.Run("first release", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.answer("releases", "1", []any{[]any{}})
		out, err := newestVersion(a, "v0.1.0")
		require.NoError(t, err, out)
		require.Equal(t, "true\n", out)
	})
	t.Run("API error", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.fail("releases", "1")
		out, err := newestVersion(a, "v0.5.0")
		require.Error(t, err)
		require.NotContains(t, out, "true")
	})
	t.Run("API error after the first page", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.failAfter("releases", publishedReleases()[:1])
		out, err := newestVersion(a, "v0.4.9")
		require.Error(t, err)
		require.NotContains(t, out, "true")
	})
	t.Run("empty answer", func(t *testing.T) {
		a := newReleaseAnswers(t)
		a.write("repos_owner_project_releases.1", nil, 0o600)
		_, err := newestVersion(a, "v0.5.0")
		require.Error(t, err)
	})
}

func TestReleaseMarksOnlyTheNewestVersionAsLatest(t *testing.T) {
	workflow := readWorkflowFile(t, "release.yml")
	image := workflowJob(t, workflow, "image")
	steps := workflowSteps(t, image)
	index := stepIndex(t, steps, func(step map[string]any) bool { return step["id"] == "newest" })
	require.GreaterOrEqual(t, index, 0)
	require.Less(t, index, stepIndex(t, steps, uses("docker/metadata-action")))
	require.NotContains(t, steps[index], "if")
	require.NotContains(t, steps[index], "continue-on-error")
	env := stepEnv(t, steps[index])
	require.Len(t, env, 1)
	require.Equal(t, "${{ github.token }}", env["GH_TOKEN"])
	require.Equal(t, `latest=$(.github/scripts/newest-version.sh "$GITHUB_REPOSITORY" "$GITHUB_REF_NAME")
echo "latest=$latest" >> "$GITHUB_OUTPUT"
`, steps[index]["run"])
	require.Equal(t, "latest=${{ steps.newest.outputs.latest }}", stepInputs(t, stepUsing(t, steps, "docker/metadata-action"))["flavor"])
	require.Equal(t, map[string]any{"latest": "${{ steps.newest.outputs.latest }}"}, image["outputs"])

	publish := workflowSteps(t, workflowJob(t, workflow, "publish"))
	last := publish[len(publish)-1]
	env = stepEnv(t, last)
	require.Len(t, env, 2)
	require.Equal(t, "${{ github.token }}", env["GH_TOKEN"])
	require.Equal(t, "${{ needs.image.outputs.latest }}", env["LATEST"])
	require.Contains(t, last["run"], `--latest="$LATEST"`)
}
