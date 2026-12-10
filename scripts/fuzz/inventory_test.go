package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

const (
	reporterPackage   = "github.com/Victoroide/quarry-rag/.github/scripts/testreport"
	reporterDirectory = ".github/scripts/testreport"
)

func TestDiscoveryCoversEveryRootModuleFuzzPackage(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	root, err := filepath.Abs(repositoryRoot)
	require.NoError(t, err)

	goMod, err := os.ReadFile(filepath.Join(repositoryRoot, "go.mod"))
	require.NoError(t, err)
	require.False(t, testutil.HasGoModIgnoreDirective(goMod), "go.mod contains an ignore directive; update this walk to model ignored directories")

	testFiles, err := testutil.ModuleGoFiles(root, func(name string) bool { return strings.HasSuffix(name, "_test.go") })
	require.NoError(t, err)

	walked := make(map[string][]string)
	for dir, files := range testFiles {
		targets, targetErr := discoverTargets(dir, files)
		require.NoError(t, targetErr)
		if len(targets) == 0 {
			continue
		}
		rel, relErr := filepath.Rel(root, dir)
		require.NoError(t, relErr)
		walked[filepath.ToSlash(rel)] = targets
	}

	discovered, err := discover(t.Context(), root, "", modulePatterns)
	require.NoError(t, err)
	got := make(map[string][]string, len(discovered))
	for _, pkg := range discovered {
		got[pkg.Directory] = pkg.Targets
	}

	require.Contains(t, walked, reporterDirectory)
	require.Contains(t, got, reporterDirectory)
	require.Equal(t, walked, got)
}

func TestReporterSelectorListsTargets(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	root, err := filepath.Abs(repositoryRoot)
	require.NoError(t, err)

	discovered, err := discover(t.Context(), root, reporterPackage, modulePatterns)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	require.Equal(t, reporterPackage, discovered[0].Path)
	require.Equal(t, reporterDirectory, discovered[0].Directory)
	require.NotEmpty(t, discovered[0].Targets)

	cmd := exec.CommandContext(t.Context(), "go", "run", "./scripts/fuzz", "-package="+reporterPackage)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	raw := strings.TrimSuffix(string(output), "\n")
	require.NotEmpty(t, raw)
	var gotTargets []string
	for line := range strings.SplitSeq(raw, "\n") {
		pkg, target, ok := strings.Cut(line, "\t")
		require.True(t, ok, "%q", line)
		require.Equal(t, reporterPackage, pkg)
		gotTargets = append(gotTargets, target)
	}
	require.Equal(t, discovered[0].Targets, gotTargets)
}
