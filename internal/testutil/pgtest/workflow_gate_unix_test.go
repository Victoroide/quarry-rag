//go:build unix

package pgtest

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestWorkflowRaceCheckFailsUnlessEveryRaceJobSucceeded runs the script of the
// required race check with each combination of one race job result that is not
// success. The check must pass only when every race job reports success.
func TestWorkflowRaceCheckFailsUnlessEveryRaceJobSucceeded(t *testing.T) {
	check, ok := raceCheckJob(t)
	if !ok || len(check.Steps) != 1 {
		t.Fatalf("the required race check must be one job with one step")
	}
	script := check.Steps[0].Run
	ids := sortedJobIDs(loadRaceJobs(t))

	run := func(results map[string]string) error {
		env := []string{"PATH=" + os.Getenv("PATH")}
		for _, id := range ids {
			env = append(env, raceResultVariable(id)+"="+results[id])
		}
		return runShellScript(t.Context(), script, env)
	}

	allSucceeded := make(map[string]string, len(ids))
	for _, id := range ids {
		allSucceeded[id] = "success"
	}
	if err := run(allSucceeded); err != nil {
		t.Fatalf("the check failed although every race job succeeded: %v", err)
	}
	for _, id := range ids {
		for _, result := range []string{"failure", "canceled", "skipped", "Success", ""} {
			results := make(map[string]string, len(ids))
			for other, value := range allSucceeded {
				results[other] = value
			}
			results[id] = result
			if err := run(results); err == nil {
				t.Errorf("the check passed with %s = %q", id, result)
			}
		}
	}
}

func runShellScript(ctx context.Context, script string, env []string) error {
	shell, err := exec.LookPath("sh")
	if err != nil {
		return err
	}
	cmd := &exec.Cmd{Path: shell, Args: []string{"sh", "-e", "-c", script}, Env: env, WaitDelay: time.Second}
	if err := cmd.Start(); err != nil {
		return err
	}
	stopKill := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stopKill()
	return cmd.Wait()
}
