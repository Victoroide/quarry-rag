package testutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModuleGoFilesSkipsExcludedAndNestedModules(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod":                            "module example.com/root\n\ngo 1.27.4\n",
		"internal/app/app.go":               "package app\n",
		"internal/app/app_test.go":          "package app\n",
		".github/scripts/tool/tool.go":      "package main\n",
		"_tools/probe/probe.go":             "package probe\n",
		".git/ignored/ignored.go":           "package ignored\n",
		"vendor/dep/dep.go":                 "package dep\n",
		"internal/app/testdata/fixture.go":  "package fixture\n",
		"tools/nested/go.mod":               "module example.com/nested\n\ngo 1.27.4\n",
		"tools/nested/nested.go":            "package nested\n",
		"internal/excluded/only_ignored.go": "//go:build ignore\n\npackage excluded\n",
	}
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}

	all, err := ModuleGoFiles(root, func(string) bool { return true })
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		filepath.Join(root, "internal", "app"):            {"app.go", "app_test.go"},
		filepath.Join(root, ".github", "scripts", "tool"): {"tool.go"},
		filepath.Join(root, "_tools", "probe"):            {"probe.go"},
	}, all)

	tests, err := ModuleGoFiles(root, func(name string) bool { return strings.HasSuffix(name, "_test.go") })
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		filepath.Join(root, "internal", "app"): {"app_test.go"},
	}, tests)
}

func TestHasGoModIgnoreDirective(t *testing.T) {
	require.False(t, HasGoModIgnoreDirective([]byte("module example.com\n\ngo 1.27.4\n// ignore ./skip\n")))
	require.True(t, HasGoModIgnoreDirective([]byte("module example.com\n\nignore ./skip\n")))
	require.True(t, HasGoModIgnoreDirective([]byte("module example.com\n\nignore\t./skip\n")))
	require.True(t, HasGoModIgnoreDirective([]byte("module example.com\n\nignore (\n\t./skip\n)\n")))
	require.True(t, HasGoModIgnoreDirective([]byte("module example.com\n\nignore(\n\t./skip\n)\n")))
}
