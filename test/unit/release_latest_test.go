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

func TestReleaseNewestPatchOfAMinorVersion(t *testing.T) {
	for tag, newest := range map[string]string{
		"v0.4.11":      "true",
		"v0.4.10":      "true",
		"v0.4.9":       "false",
		"v0.2.2":       "true",
		"v0.2.0":       "false",
		"v0.40.0":      "true",
		"v0.4.11-rc.1": "false",
	} {
		t.Run(tag, func(t *testing.T) {
			a := newReleaseAnswers(t)
			a.answer("releases", "1", publishedReleases())
			out, err := a.script("newest-version.sh", "TAG="+tag, "COMMIT=minor")
			require.NoError(t, err, out)
			require.Equal(t, newest+"\n", out)
		})
	}
}

// The scripts look for the newest version right before they use the answer, so
// a job that runs again later does not use an old one.
func TestReleaseMarksOnlyTheNewestVersionAsLatest(t *testing.T) {
	workflow := readWorkflowFile(t, "release.yml")
	require.NotContains(t, workflowText(t, "release.yml"), "newest-version.sh")
	image := workflowJob(t, workflow, "image")
	require.Equal(t, map[string]any{
		"name":   "${{ steps.image.outputs.name }}",
		"digest": "${{ steps.published.outputs.digest || steps.push.outputs.digest }}",
	}, image["outputs"])

	for name, step := range map[string]struct {
		run string
		env map[string]any
	}{
		"publish": {
			`.github/scripts/publish-release.sh "$GITHUB_REPOSITORY" "$GITHUB_REF_NAME" dist`,
			map[string]any{},
		},
		"image-tags": {
			`.github/scripts/image-tags.sh add "$IMAGE" "$GITHUB_REF_NAME" "$DIGEST" "$GITHUB_REPOSITORY"`,
			map[string]any{
				"IMAGE":  "${{ needs.image.outputs.name }}",
				"DIGEST": "${{ needs.image.outputs.digest }}",
			},
		},
	} {
		steps := workflowSteps(t, workflowJob(t, workflow, name))
		last := steps[len(steps)-1]
		require.Equal(t, step.run, last["run"])
		env := stepEnv(t, last)
		require.Equal(t, "${{ github.token }}", env["GH_TOKEN"])
		delete(env, "GH_TOKEN")
		require.Equal(t, step.env, env)
		for _, each := range steps {
			require.NotContains(t, each, "if")
			require.NotContains(t, each, "continue-on-error")
		}
	}
}
