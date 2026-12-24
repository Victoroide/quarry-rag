package pgtest

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// requiredRaceCheck is the status check that branch rules require. Only the
// job that waits for every race job carries this name.
const requiredRaceCheck = "Test with race detection"

type workflowStep struct {
	Name  string            `yaml:"name"`
	If    string            `yaml:"if"`
	Shell string            `yaml:"shell"`
	Env   map[string]string `yaml:"env"`
	Run   string            `yaml:"run"`
}

type raceJob struct {
	Name           string            `yaml:"name"`
	If             string            `yaml:"if"`
	Needs          []string          `yaml:"needs"`
	TimeoutMinutes int               `yaml:"timeout-minutes"`
	Env            map[string]string `yaml:"env"`
	Services       map[string]struct {
		Image   string `yaml:"image"`
		Command string `yaml:"command"`
	} `yaml:"services"`
	Steps []workflowStep `yaml:"steps"`
}

func TestWorkflowPinsRaceSuiteBudget(t *testing.T) {
	for id, job := range loadRaceJobs(t) {
		if job.TimeoutMinutes != 20 {
			t.Errorf("%s: race job timeout = %d minutes, want 20", id, job.TimeoutMinutes)
		}
		step, command, ok := raceSuiteStep(job)
		if !ok {
			t.Errorf("%s: race job does not run the race suite", id)
			continue
		}
		fields := strings.Fields(command)
		for _, arg := range []string{"-race", "-count=1", "-parallel=4", "-timeout=10m", "-json"} {
			if !slices.Contains(fields, arg) {
				t.Errorf("%s: race suite command is missing %s: %s", id, arg, command)
			}
		}
		if got := step.Env["QUARRY_TEST_SHARED_DB_PARALLEL"]; got != "1" {
			t.Errorf("%s: race suite parallel opt-in = %q, want 1", id, got)
		}
		_, moduleShard := job.Env["MODULE_SHARD"]
		_, storeShard := job.Env["QUARRY_TEST_POSTGRES_STORE_SHARD"]
		if moduleShard == storeShard {
			t.Errorf("%s: a race job runs one shard, of the module or of the store tests", id)
		}
		if moduleShard && !slices.Contains(fields, `"${packages[@]}"`) {
			t.Errorf("%s: a module race job must run the packages of its shard: %s", id, command)
		}
	}
}

// raceSuiteCommand returns the line of a step script that runs the race suite
// through go test with JSON output, ignoring whatever it is piped into.
func raceSuiteCommand(script string) (string, bool) {
	for line := range strings.Lines(script) {
		command, _, _ := strings.Cut(line, "|")
		fields := strings.Fields(command)
		if len(fields) >= 2 && fields[0] == "go" && fields[1] == "test" && slices.Contains(fields, "-json") {
			return command, true
		}
	}
	return "", false
}

func raceSuiteStep(job raceJob) (workflowStep, string, bool) {
	for _, step := range job.Steps {
		if command, ok := raceSuiteCommand(step.Run); ok {
			return step, command, true
		}
	}
	return workflowStep{}, "", false
}

// raceSuiteIndex returns the position of the step that runs the race suite, or
// -1 when the job has none.
func raceSuiteIndex(job raceJob) int {
	return slices.IndexFunc(job.Steps, func(step workflowStep) bool {
		_, ok := raceSuiteCommand(step.Run)
		return ok
	})
}

func loadWorkflowJobs(t *testing.T) map[string]raceJob {
	t.Helper()
	data, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]raceJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	return workflow.Jobs
}

// loadRaceJobs returns the jobs that run against both database services,
// keyed by job id. The first module shard, id test, must be one of them.
func loadRaceJobs(t *testing.T) map[string]raceJob {
	t.Helper()
	jobs := make(map[string]raceJob)
	for id, job := range loadWorkflowJobs(t) {
		_, hasPostgres := job.Services["postgres"]
		_, hasPgvector := job.Services["pgvector"]
		if hasPostgres && hasPgvector {
			jobs[id] = job
		}
	}
	if _, ok := jobs["test"]; !ok {
		t.Fatal("the first module race job, test, is missing or has no database services")
	}
	return jobs
}

// sortedJobIDs lists job ids in a fixed order so that failures read the same on every run.
func sortedJobIDs(jobs map[string]raceJob) []string {
	return slices.Sorted(maps.Keys(jobs))
}

// TestWorkflowServicesUseTheLocalImages keeps the services of the race job on
// the images the helper starts when no service is configured, so that both
// paths test the same servers.
func TestWorkflowServicesUseTheLocalImages(t *testing.T) {
	jobs := loadRaceJobs(t)
	for _, id := range sortedJobIDs(jobs) {
		services := jobs[id].Services
		if got := services["postgres"].Image; !strings.HasPrefix(got, image+"@sha256:") || len(got) != len(image)+len("@sha256:")+64 {
			t.Errorf("%s: the postgres service uses %q, want %s pinned by a digest", id, got, image)
		}
		if got := services["postgres"].Image; got != replicationImage {
			t.Errorf("%s: the postgres service uses %q, want %s for replication", id, got, replicationImage)
		}
		if got := services["pgvector"].Image; got != vectorImage {
			t.Errorf("%s: the pgvector service uses %q, want %q", id, got, vectorImage)
		}
	}
}

// TestWorkflowServicesRunWithoutDurability keeps the race job's disposable
// database services on the settings that skip crash durability, and keeps
// the job checking them before the suite runs. Tests that need durable
// servers start their own through StartReplication or StartIsolated.
func TestWorkflowServicesRunWithoutDurability(t *testing.T) {
	jobs := loadRaceJobs(t)
	want := []string{"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off"}
	for _, id := range sortedJobIDs(jobs) {
		job := jobs[id]
		for _, name := range []string{"postgres", "pgvector"} {
			if got := strings.Fields(job.Services[name].Command); !slices.Equal(got, want) {
				t.Errorf("%s: the %s service command is %q, want %q", id, name, got, want)
			}
		}
		if err := checkDurabilityBeforeSuite(job); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
}

// checkDurabilityBeforeSuite requires a step that verifies both database
// services run without durability, placed before the step that runs the suite.
func checkDurabilityBeforeSuite(job raceJob) error {
	checkIndex, suiteIndex := -1, -1
	for i, step := range job.Steps {
		if checkIndex < 0 &&
			strings.Contains(step.Run, "current_setting('full_page_writes')") &&
			strings.Contains(step.Run, `"$POSTGRES_CONTAINER" "$PGVECTOR_CONTAINER"`) &&
			strings.Contains(step.Run, "grep -Fx 'off off off'") {
			checkIndex = i
		}
		if _, ok := raceSuiteCommand(step.Run); ok && suiteIndex < 0 {
			suiteIndex = i
		}
	}
	switch {
	case checkIndex < 0:
		return errors.New("the race job must check that both database services run without durability before the suite")
	case suiteIndex < 0:
		return errors.New("race job does not run the race suite")
	case checkIndex >= suiteIndex:
		return fmt.Errorf("the durability check is step %d and must come before the race suite at step %d", checkIndex, suiteIndex)
	}
	return nil
}

// TestDurabilityCheckMustPrecedeSuite proves the ordering requirement by
// moving the check behind the suite in a copy of the job, and by removing it.
func TestDurabilityCheckMustPrecedeSuite(t *testing.T) {
	jobs := loadRaceJobs(t)
	for _, id := range sortedJobIDs(jobs) {
		t.Run(id, func(t *testing.T) { checkDurabilityOrderingIsEnforced(t, jobs[id]) })
	}
}

func checkDurabilityOrderingIsEnforced(t *testing.T, job raceJob) {
	t.Helper()
	if err := checkDurabilityBeforeSuite(job); err != nil {
		t.Fatalf("the workflow itself must satisfy the ordering: %v", err)
	}
	var checkIndex, suiteIndex int
	for i, step := range job.Steps {
		if _, ok := raceSuiteCommand(step.Run); ok {
			suiteIndex = i
		}
		if strings.Contains(step.Run, "grep -Fx 'off off off'") {
			checkIndex = i
		}
	}
	if checkIndex >= suiteIndex {
		t.Fatalf("setup: check at %d, suite at %d", checkIndex, suiteIndex)
	}

	moved := raceJob{Steps: slices.Clone(job.Steps)}
	check := moved.Steps[checkIndex]
	moved.Steps = slices.Delete(moved.Steps, checkIndex, checkIndex+1)
	moved.Steps = slices.Insert(moved.Steps, suiteIndex, check) // after the suite, which shifted down by one
	if err := checkDurabilityBeforeSuite(moved); err == nil {
		t.Error("a check placed after the suite was accepted")
	}

	removed := raceJob{Steps: slices.Delete(slices.Clone(job.Steps), checkIndex, checkIndex+1)}
	if err := checkDurabilityBeforeSuite(removed); err == nil {
		t.Error("a workflow without the check was accepted")
	}
}

// runnerCPUStep returns the index and step that print the runner's CPU model.
func runnerCPUStep(job raceJob) (int, workflowStep, bool) {
	for i, step := range job.Steps {
		if strings.Contains(step.Run, `"$CPUINFO"`) && strings.Contains(step.Run, `echo "cpu: $model"`) {
			return i, step, true
		}
	}
	return -1, workflowStep{}, false
}

// checkRunnerCPUBeforeSuite requires an unconditional step that names the
// runner's CPU model from /proc/cpuinfo, placed before the durability check and
// before the step that runs the suite, so that the line is logged even when a
// later step fails.
func checkRunnerCPUBeforeSuite(job raceJob) error {
	cpuIndex, cpu, ok := runnerCPUStep(job)
	if !ok {
		return errors.New("the race job must print the runner CPU model before the suite")
	}
	if got := cpu.Env["CPUINFO"]; got != "/proc/cpuinfo" {
		return fmt.Errorf("the runner CPU step reads %q, want /proc/cpuinfo", got)
	}
	if cpu.If != "" {
		return fmt.Errorf("the runner CPU step is conditional (%q) and must run in every race job", cpu.If)
	}
	suiteIndex := raceSuiteIndex(job)
	if suiteIndex < 0 {
		return errors.New("race job does not run the race suite")
	}
	if cpuIndex >= suiteIndex {
		return fmt.Errorf("the runner CPU step is step %d and must come before the race suite at step %d", cpuIndex, suiteIndex)
	}
	for i, step := range job.Steps {
		if strings.Contains(step.Run, "grep -Fx 'off off off'") && cpuIndex >= i {
			return fmt.Errorf("the runner CPU step is step %d and must come before the durability check at step %d", cpuIndex, i)
		}
	}
	return nil
}

// TestWorkflowNamesTheRunnerCPUBeforeTheSuite keeps every race job, including
// a shard job added later that reuses the shared steps, printing its own runner
// CPU model with the same script.
func TestWorkflowNamesTheRunnerCPUBeforeTheSuite(t *testing.T) {
	jobs := loadRaceJobs(t)
	var firstID, firstScript string
	for _, id := range sortedJobIDs(jobs) {
		if err := checkRunnerCPUBeforeSuite(jobs[id]); err != nil {
			t.Errorf("%s: %v", id, err)
			continue
		}
		_, step, _ := runnerCPUStep(jobs[id])
		if firstID == "" {
			firstID, firstScript = id, step.Run
			continue
		}
		if step.Run != firstScript {
			t.Errorf("%s: the runner CPU script differs from the one in %s", id, firstID)
		}
	}
}

// TestRunnerCPUCheckMustPrecedeSuite proves the check rejects a job whose
// runner CPU step runs after the suite, after the durability check, or is
// missing, or conditional.
func TestRunnerCPUCheckMustPrecedeSuite(t *testing.T) {
	jobs := loadRaceJobs(t)
	for _, id := range sortedJobIDs(jobs) {
		t.Run(id, func(t *testing.T) {
			job := jobs[id]
			if err := checkRunnerCPUBeforeSuite(job); err != nil {
				t.Fatalf("the workflow itself must satisfy the ordering: %v", err)
			}
			cpuIndex, _, _ := runnerCPUStep(job)
			suiteIndex := raceSuiteIndex(job)

			moved := raceJob{Steps: slices.Clone(job.Steps)}
			cpu := moved.Steps[cpuIndex]
			moved.Steps = slices.Delete(moved.Steps, cpuIndex, cpuIndex+1)
			moved.Steps = slices.Insert(moved.Steps, suiteIndex, cpu) // after the suite, which shifted down by one
			if err := checkRunnerCPUBeforeSuite(moved); err == nil {
				t.Error("a runner CPU step placed after the suite was accepted")
			}

			afterCheck := raceJob{Steps: slices.Clone(job.Steps)}
			cpu = afterCheck.Steps[cpuIndex]
			afterCheck.Steps = slices.Delete(afterCheck.Steps, cpuIndex, cpuIndex+1)
			checkIndex := slices.IndexFunc(afterCheck.Steps, func(step workflowStep) bool { return strings.Contains(step.Run, "grep -Fx 'off off off'") })
			afterCheck.Steps = slices.Insert(afterCheck.Steps, checkIndex+1, cpu)
			if err := checkRunnerCPUBeforeSuite(afterCheck); err == nil {
				t.Error("a runner CPU step placed after the durability check was accepted")
			}

			removed := raceJob{Steps: slices.Delete(slices.Clone(job.Steps), cpuIndex, cpuIndex+1)}
			if err := checkRunnerCPUBeforeSuite(removed); err == nil {
				t.Error("a workflow without the runner CPU step was accepted")
			}

			conditional := raceJob{Steps: slices.Clone(job.Steps)}
			conditional.Steps[cpuIndex].If = "failure()"
			if err := checkRunnerCPUBeforeSuite(conditional); err == nil {
				t.Error("a conditional runner CPU step was accepted")
			}

			elsewhere := raceJob{Steps: slices.Clone(job.Steps)}
			elsewhere.Steps[cpuIndex].Env = map[string]string{"CPUINFO": "/etc/cpuinfo"}
			if err := checkRunnerCPUBeforeSuite(elsewhere); err == nil {
				t.Error("a runner CPU step that reads another file was accepted")
			}
		})
	}
}

// TestWorkflowRaceCheckNeedsEveryRaceJob keeps the required status check a
// job that runs even when a race job fails or is canceled and passes only
// when each race job succeeded.
func TestWorkflowRaceCheckNeedsEveryRaceJob(t *testing.T) {
	check, ok := raceCheckJob(t)
	if !ok {
		return
	}
	raceIDs := sortedJobIDs(loadRaceJobs(t))
	if len(check.Services) != 0 {
		t.Errorf("the %q job starts services", requiredRaceCheck)
	}
	if check.If != "${{ always() }}" {
		t.Errorf("the %q job condition is %q, want ${{ always() }} so that a failed or canceled race job fails it instead of skipping it", requiredRaceCheck, check.If)
	}
	if got := slices.Sorted(slices.Values(check.Needs)); !slices.Equal(got, raceIDs) {
		t.Errorf("the %q job needs %q, want every race job %q", requiredRaceCheck, got, raceIDs)
	}
	if len(check.Steps) != 1 {
		t.Fatalf("the %q job has %d steps, want 1", requiredRaceCheck, len(check.Steps))
	}
	step := check.Steps[0]
	if step.Shell != "bash" {
		t.Errorf("the %q step shell = %q, want bash", requiredRaceCheck, step.Shell)
	}
	wantEnv := make(map[string]string, len(raceIDs))
	for _, id := range raceIDs {
		wantEnv[raceResultVariable(id)] = "${{ needs." + id + ".result }}"
		if !strings.Contains(step.Run, "test \"$"+raceResultVariable(id)+"\" = success\n") {
			t.Errorf("the %q step does not require %s to be success", requiredRaceCheck, raceResultVariable(id))
		}
	}
	if !maps.Equal(step.Env, wantEnv) {
		t.Errorf("the %q step environment is %v, want %v", requiredRaceCheck, step.Env, wantEnv)
	}
}

// raceCheckJob returns the single job that carries the required check name.
func raceCheckJob(t *testing.T) (raceJob, bool) {
	t.Helper()
	var found []raceJob
	for _, job := range loadWorkflowJobs(t) {
		if job.Name == requiredRaceCheck {
			found = append(found, job)
		}
	}
	if len(found) != 1 {
		t.Errorf("%d jobs are named %q, want exactly one", len(found), requiredRaceCheck)
		return raceJob{}, false
	}
	return found[0], true
}

// raceResultVariable names the environment variable that carries a race
// job's result into the required check, such as STORE_SHARD_2_RESULT.
func raceResultVariable(id string) string {
	return strings.ToUpper(strings.ReplaceAll(id, "-", "_")) + "_RESULT"
}
