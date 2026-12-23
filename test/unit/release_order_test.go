package unit

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// jobNeeds reports whether a job runs only after another one succeeded.
func jobNeeds(t *testing.T, workflow map[string]any, job, other string) bool {
	t.Helper()
	var needs []any
	switch value := workflowJob(t, workflow, job)["needs"].(type) {
	case string:
		needs = []any{value}
	case []any:
		needs = value
	}
	return slices.ContainsFunc(needs, func(need any) bool {
		name, _ := need.(string)
		return name == other || jobNeeds(t, workflow, name, other)
	})
}

func writesImageTags(step map[string]any) bool {
	inputs, _ := step["with"].(map[string]any)
	action, _ := step["uses"].(string)
	run, _ := step["run"].(string)
	return strings.HasPrefix(action, "docker/build-push-action@") && inputs["tags"] != nil ||
		strings.Contains(run, "image-tags.sh add") || strings.Contains(run, "imagetools create") || strings.Contains(run, "docker push")
}

func TestReleaseMovesTheImageTagsLast(t *testing.T) {
	workflow := readWorkflowFile(t, "release.yml")
	jobs, ok := workflow["jobs"].(map[string]any)
	require.True(t, ok)
	writers := 0
	for name := range jobs {
		for _, step := range workflowSteps(t, workflowJob(t, workflow, name)) {
			if !writesImageTags(step) {
				continue
			}
			writers++
			require.True(t, jobNeeds(t, workflow, name, "image"), "job %s moves the image tags before the image is attested (step %q)", name, step["name"])
			require.True(t, jobNeeds(t, workflow, name, "publish"), "job %s moves the image tags before the release exists (step %q)", name, step["name"])
		}
	}
	require.Equal(t, 1, writers)
}

// GitHub allows a failed job to run again for 30 days, with the files of the first run.
func TestReleaseRunCanBeRepeated(t *testing.T) {
	workflow := readWorkflowFile(t, "release.yml")
	concurrency, ok := workflow["concurrency"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, false, concurrency["cancel-in-progress"])
	upload := stepUsing(t, workflowSteps(t, workflowJob(t, workflow, "archives")), "actions/upload-artifact")
	require.EqualValues(t, 30, stepInputs(t, upload)["retention-days"])
}
