package main

import (
	"errors"
	"go/build"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
	require.False(t, hasGoModIgnoreDirective(goMod), "go.mod contains an ignore directive; update this walk to model ignored directories")

	testFiles := make(map[string][]string)
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != root {
				switch d.Name() {
				case ".git", "testdata", "vendor":
					return filepath.SkipDir
				}
				_, statErr := os.Stat(filepath.Join(path, "go.mod"))
				if statErr == nil {
					return filepath.SkipDir
				}
				if !errors.Is(statErr, os.ErrNotExist) {
					return statErr
				}
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		dir := filepath.Dir(path)
		match, matchErr := build.Default.MatchFile(dir, name)
		if matchErr != nil {
			return matchErr
		}
		if !match {
			return nil
		}
		testFiles[dir] = append(testFiles[dir], name)
		return nil
	})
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

func TestHasGoModIgnoreDirective(t *testing.T) {
	require.False(t, hasGoModIgnoreDirective([]byte("module example.com\n\ngo 1.27.4\n// ignore ./skip\n")))
	require.True(t, hasGoModIgnoreDirective([]byte("module example.com\n\nignore ./skip\n")))
	require.True(t, hasGoModIgnoreDirective([]byte("module example.com\n\nignore (\n\t./skip\n)\n")))
	require.True(t, hasGoModIgnoreDirective([]byte("module example.com\n\nignore(\n\t./skip\n)\n")))
}

func hasGoModIgnoreDirective(goMod []byte) bool {
	for line := range strings.SplitSeq(string(goMod), "\n") {
		code, _, _ := strings.Cut(line, "//")
		trimmed := strings.TrimSpace(code)
		if trimmed == "ignore" ||
			strings.HasPrefix(trimmed, "ignore ") ||
			strings.HasPrefix(trimmed, "ignore\t") ||
			strings.HasPrefix(trimmed, "ignore(") {
			return true
		}
	}
	return false
}
