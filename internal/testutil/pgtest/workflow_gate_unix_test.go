//go:build unix

package pgtest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
	_, err := runShell(ctx, "sh", []string{"-e"}, script, env)
	return err
}

// runShell runs a script with the named shell and returns what it wrote to
// standard output. Standard error is discarded.
func runShell(ctx context.Context, name string, flags []string, script string, env []string) (string, error) {
	shell, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	var stdout bytes.Buffer
	cmd := &exec.Cmd{Path: shell, Args: append(append([]string{name}, flags...), "-c", script), Env: env, Stdout: &stdout, WaitDelay: time.Second}
	if startErr := cmd.Start(); startErr != nil {
		return "", startErr
	}
	stopKill := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stopKill()
	err = cmd.Wait()
	return stdout.String(), err
}

const (
	cpuinfoTwoProcessors = "processor\t: 0\nvendor_id\t: AuthenticAMD\nmodel name\t: AMD EPYC 7763 64-Core Processor\ncpu MHz\t\t: 2445.426\n\nprocessor\t: 1\nvendor_id\t: AuthenticAMD\nmodel name\t: AMD EPYC 7763 64-Core Processor\n"
	cpuinfoColonAndSpace = "processor\t: 0\nmodel name\t:   Vendor: Model 1.5 : Rev A   \n"
	cpuinfoArm           = "processor\t: 0\nBogoMIPS\t: 50.00\nCPU implementer\t: 0x41\nCPU part\t: 0xd0c\n"
	cpuinfoSecondOnly    = "processor\t: 0\nvendor_id\t: Generic\n\nprocessor\t: 1\nmodel name\t: Intel(R) Xeon(R) 6975P-C\n"
)

// TestWorkflowRunnerCPUScript runs the script of the runner CPU step against
// sample files of the format /proc/cpuinfo uses. The step must always succeed,
// so that a runner without a model name logs a warning and not a failed job.
func TestWorkflowRunnerCPUScript(t *testing.T) {
	_, step, ok := runnerCPUStep(loadRaceJobs(t)["test"])
	if !ok {
		t.Fatal("the module race job has no runner CPU step")
	}
	dir := t.TempDir()
	sample := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	missing := filepath.Join(dir, "missing")
	empty := sample("empty", "")
	arm := sample("arm", cpuinfoArm)
	unknown := func(path string) string {
		return "::warning title=Runner CPU::" + path + " names no CPU model\ncpu: unknown\n"
	}
	cases := []struct {
		name string
		path string
		want string
	}{
		{"two processors", sample("x86", cpuinfoTwoProcessors), "cpu: AMD EPYC 7763 64-Core Processor\n"},
		{"trailing spaces and a colon", sample("colon", cpuinfoColonAndSpace), "cpu: Vendor: Model 1.5 : Rev A\n"},
		{"model name on the second processor only", sample("second", cpuinfoSecondOnly), "cpu: Intel(R) Xeon(R) 6975P-C\n"},
		{"no model name", arm, unknown(arm)},
		{"missing file", missing, unknown(missing)},
		{"empty file", empty, unknown(empty)},
	}
	// GitHub runs a bash step as bash --noprofile --norc -eo pipefail.
	shell, flags := "bash", []string{"--noprofile", "--norc", "-e", "-o", "pipefail"}
	if _, err := exec.LookPath("bash"); err != nil {
		shell, flags = "sh", []string{"-e"}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{"PATH=" + os.Getenv("PATH"), "CPUINFO=" + tc.path}
			got, err := runShell(t.Context(), shell, flags, step.Run, env)
			if err != nil {
				t.Fatalf("the runner CPU step failed: %v", err)
			}
			if got != tc.want {
				t.Errorf("stdout = %q, want %q", got, tc.want)
			}
		})
	}
}
