package unit

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func readCodeQLWorkflow(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/codeql.yml")
	require.NoError(t, err)
	var workflow map[string]any
	require.NoError(t, yaml.Load(data, &workflow))
	return workflow
}

func TestCodeQLConcurrency(t *testing.T) {
	workflow := readCodeQLWorkflow(t)
	require.Equal(t, map[string]any{
		"group":              "${{ github.workflow }}-${{ github.event_name }}-${{ github.event.pull_request.number || github.sha }}",
		"cancel-in-progress": "${{ github.event_name == 'pull_request' }}",
	}, workflow["concurrency"])
}

func TestCodeQLTriggers(t *testing.T) {
	workflow := readCodeQLWorkflow(t)
	triggers, ok := workflow["on"].(map[string]any)
	require.True(t, ok, "expected named workflow triggers")
	for _, event := range []string{"push", "pull_request"} {
		require.Equal(t, map[string]any{"branches": []any{"main", "release/*"}}, triggers[event], event)
	}
	require.Equal(t, []any{map[string]any{"cron": "31 4 * * *"}}, triggers["schedule"])
}

const nestedModuleExample = "tools/diagrams"

// nestedModuleDirs returns the sorted slash paths of directories below the
// repository root, other than the root itself, that hold a go.mod. The root
// module's package patterns never reach them. Directories named .git, vendor,
// testdata or node_modules and checkouts that carry their own .git entry are
// skipped, as in findDirectDefaultLoggerSwaps; hidden directories are walked.
func nestedModuleDirs(repository fs.FS) ([]string, error) {
	var dirs []string
	err := fs.WalkDir(repository, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		if base := entry.Name(); base == ".git" || base == "vendor" || base == "testdata" || base == "node_modules" {
			return fs.SkipDir
		}
		if name == "." {
			return nil
		}
		if _, statErr := fs.Stat(repository, path.Join(name, ".git")); statErr == nil {
			return fs.SkipDir
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
		info, statErr := fs.Stat(repository, path.Join(name, "go.mod"))
		switch {
		case statErr == nil && !info.IsDir():
			dirs = append(dirs, name)
		case statErr != nil && !os.IsNotExist(statErr):
			return statErr
		}
		return nil
	})
	slices.Sort(dirs)
	return dirs, err
}

func TestNestedModuleDirs(t *testing.T) {
	file := &fstest.MapFile{Data: []byte("module m\n")}
	repository := fstest.MapFS{
		"go.mod":                  file,
		"tools/diagrams/go.mod":   file,
		".github/tool/go.mod":     file,
		"testdata/m/go.mod":       file,
		"vendor/m/go.mod":         file,
		"node_modules/m/go.mod":   file,
		"nested/.git":             &fstest.MapFile{Data: []byte("gitdir: elsewhere\n")},
		"nested/go.mod":           file,
		"nested/inner/go.mod":     file,
		"plain/main.go":           &fstest.MapFile{Data: []byte("package main\n")},
		"dirmod/go.mod/keep.txt":  file,
		"tools/diagrams/sub/a.go": &fstest.MapFile{Data: []byte("package sub\n")},
	}
	dirs, err := nestedModuleDirs(repository)
	require.NoError(t, err)
	require.Equal(t, []string{".github/tool", nestedModuleExample}, dirs)

	dirs, err = nestedModuleDirs(fstest.MapFS{"go.mod": file})
	require.NoError(t, err)
	require.Empty(t, dirs)
}

func TestCodeQLBuildsEveryNestedModule(t *testing.T) {
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	dirs, err := nestedModuleDirs(root.FS())
	require.NoError(t, err)
	require.Contains(t, dirs, nestedModuleExample, "the walk must see the diagrams module")

	steps := workflowSteps(t, workflowJob(t, readCodeQLWorkflow(t), "analyze"))
	initIndex := stepIndex(t, steps, uses("github/codeql-action/init"))
	analyzeIndex := stepIndex(t, steps, uses("github/codeql-action/analyze"))
	require.GreaterOrEqual(t, initIndex, 0, "CodeQL init step missing")
	require.Greater(t, analyzeIndex, initIndex, "CodeQL analyze step must follow init")

	for _, dir := range dirs {
		var found []int
		for index, step := range steps {
			if workingDirectory, _ := step["working-directory"].(string); workingDirectory != "" && path.Clean(workingDirectory) == dir {
				found = append(found, index)
			}
		}
		require.Len(t, found, 1, "CodeQL job analyze needs exactly one step with working-directory %s", dir)
		index := found[0]
		step := steps[index]
		require.NotContains(t, step, "if", "the build of %s must not be conditional", dir)
		require.Greater(t, index, initIndex, "the build of %s must follow CodeQL init", dir)
		require.Less(t, index, analyzeIndex, "the build of %s must precede CodeQL analyze", dir)
		run, _ := step["run"].(string)
		patterns, matched := extractGatePatterns([]string{run}, isGoBuildCommand, false)
		require.Positive(t, matched, "the step in %s must run go build", dir)
		require.Contains(t, patterns, "./...", "the build of %s must build ./...", dir)
		for _, hidden := range hiddenModulePackages(t, dir) {
			require.Contains(t, patterns, hidden, "the build of %s must build hidden package %s", dir, hidden)
		}
	}
}
