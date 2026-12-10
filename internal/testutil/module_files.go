package testutil

import (
	"errors"
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// HasGoModIgnoreDirective reports whether go.mod content contains an ignore
// directive, which excludes directories from the ./... pattern and which ModuleGoFiles
// does not model.
func HasGoModIgnoreDirective(goMod []byte) bool {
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

// ModuleGoFiles walks the module rooted at root and returns the Go file names per
// absolute directory for which keep returns true and whose build constraints
// match the host platform. It skips .git, testdata and vendor directories and
// nested modules, which is what the go command does for ./... patterns, and it
// keeps directories whose names begin with "." or "_".
func ModuleGoFiles(root string, keep func(name string) bool) (map[string][]string, error) {
	found := make(map[string][]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path == root {
				return nil
			}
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
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || !keep(name) {
			return nil
		}
		dir := filepath.Dir(path)
		match, matchErr := build.Default.MatchFile(dir, name)
		if matchErr != nil {
			return matchErr
		}
		if match {
			found[dir] = append(found[dir], name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}
