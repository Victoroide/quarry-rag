package pgtest

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

type raceJob struct {
	TimeoutMinutes int `yaml:"timeout-minutes"`
	Services       map[string]struct {
		Image   string `yaml:"image"`
		Command string `yaml:"command"`
	} `yaml:"services"`
	Steps []struct {
		Env map[string]string `yaml:"env"`
		Run string            `yaml:"run"`
	} `yaml:"steps"`
}

func TestWorkflowPinsRaceSuiteBudget(t *testing.T) {
	job := loadRaceJob(t)
	if job.TimeoutMinutes != 20 {
		t.Errorf("race job timeout = %d minutes, want 20", job.TimeoutMinutes)
	}
	for _, step := range job.Steps {
		command, ok := raceSuiteCommand(step.Run)
		if !ok {
			continue
		}
		fields := strings.Fields(command)
		for _, arg := range []string{"-race", "-count=1", "-parallel=4", "-timeout=10m", "-json"} {
			if !slices.Contains(fields, arg) {
				t.Errorf("race suite command is missing %s: %s", arg, command)
			}
		}
		if got := step.Env["QUARRY_TEST_SHARED_DB_PARALLEL"]; got != "1" {
			t.Errorf("race suite parallel opt-in = %q, want 1", got)
		}
		return
	}
	t.Error("race job does not run the race suite")
}

// raceSuiteCommand returns the line of a step script that runs the whole
// module through go test, ignoring whatever it is piped into.
func raceSuiteCommand(script string) (string, bool) {
	for line := range strings.Lines(script) {
		command, _, _ := strings.Cut(line, "|")
		fields := strings.Fields(command)
		if len(fields) >= 2 && fields[0] == "go" && fields[1] == "test" && slices.Contains(fields, "./...") {
			return command, true
		}
	}
	return "", false
}

func loadRaceJob(t *testing.T) raceJob {
	t.Helper()
	data, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs struct {
			Test raceJob `yaml:"test"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	return workflow.Jobs.Test
}

// TestWorkflowServicesUseTheLocalImages keeps the services of the race job on
// the images the helper starts when no service is configured, so that both
// paths test the same servers.
func TestWorkflowServicesUseTheLocalImages(t *testing.T) {
	services := loadRaceJob(t).Services
	if got := services["postgres"].Image; !strings.HasPrefix(got, image+"@sha256:") || len(got) != len(image)+len("@sha256:")+64 {
		t.Errorf("the postgres service uses %q, want %s pinned by a digest", got, image)
	}
	if got := services["postgres"].Image; got != replicationImage {
		t.Errorf("the postgres service uses %q, want %s for replication", got, replicationImage)
	}
	if got := services["pgvector"].Image; got != vectorImage {
		t.Errorf("the pgvector service uses %q, want %q", got, vectorImage)
	}
}

// TestWorkflowServicesRunWithoutDurability keeps the race job's disposable
// database services on the settings that skip crash durability, and keeps
// the job checking them before the suite runs. Tests that need durable
// servers start their own through StartReplication or StartIsolated.
func TestWorkflowServicesRunWithoutDurability(t *testing.T) {
	job := loadRaceJob(t)
	want := []string{"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off"}
	for _, name := range []string{"postgres", "pgvector"} {
		if got := strings.Fields(job.Services[name].Command); !slices.Equal(got, want) {
			t.Errorf("the %s service command is %q, want %q", name, got, want)
		}
	}
	if err := checkDurabilityBeforeSuite(job); err != nil {
		t.Error(err)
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
	job := loadRaceJob(t)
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

func TestWorkflowRunsReportToolWithRaceDetection(t *testing.T) {
	// The Go package pattern ./... excludes directories starting with a dot.
	for _, step := range loadRaceJob(t).Steps {
		fields := strings.Fields(step.Run)
		if len(fields) >= 2 && fields[0] == "go" && fields[1] == "test" &&
			slices.Contains(fields, "./.github/scripts/testreport") &&
			slices.Contains(fields, "-race") && slices.Contains(fields, "-count=1") {
			return
		}
	}
	t.Error("the race job must explicitly test ./.github/scripts/testreport with -race and -count=1")
}
