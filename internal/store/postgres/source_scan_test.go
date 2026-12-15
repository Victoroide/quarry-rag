package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// parsePackageSources parses every non-test Go source file in the current
// package directory.
func parsePackageSources(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	names, err := filepath.Glob("*.go")
	require.NoError(t, err)

	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, parseErr, name)
		files = append(files, file)
	}
	require.NotEmpty(t, files)
	return fset, files
}

// importName returns the local identifier a file binds to path, or the empty
// string if the file does not import path.
func importName(file *ast.File, path string) string {
	for _, imp := range file.Imports {
		unquoted, err := strconv.Unquote(imp.Path.Value)
		if err != nil || unquoted != path {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		parts := strings.Split(unquoted, "/")
		if len(parts) >= 2 && isMajorVersionSegment(parts[len(parts)-1]) {
			return parts[len(parts)-2]
		}
		return parts[len(parts)-1]
	}
	return ""
}

func isMajorVersionSegment(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}
