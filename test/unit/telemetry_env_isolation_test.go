package unit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

const (
	configImportPath   = "github.com/Victoroide/quarry-rag/internal/config"
	testutilImportPath = "github.com/Victoroide/quarry-rag/internal/testutil"
)

// TestPackagesThatLoadConfigurationIsolateTelemetryEnv requires every package
// whose tests exercise configuration loading to clear inherited OTEL_ and
// LANGSMITH_ variables in TestMain through testutil.ClearTelemetryEnv.
// Configuration loading validates those variables, so a value the host or a
// container image build exports, such as
// OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc, would fail tests that never mention
// tracing.
//
// A package is covered when any of its files calls config.Load (or Load inside
// the config package itself) or a test file passes an OTEL_ or LANGSMITH_ name
// to Setenv, Getenv, LookupEnv or Unsetenv. The walk parses files without type
// information, so it does not follow configuration loaded by another package.
func TestPackagesThatLoadConfigurationIsolateTelemetryEnv(t *testing.T) {
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, root.Close())
	}()

	missing, covered, err := findPackagesWithoutTelemetryIsolation(root.FS())
	require.NoError(t, err)
	require.NotEmpty(t, covered, "the walk found no package that loads configuration")
	require.Empty(t, missing, "packages whose tests load configuration must call testutil.ClearTelemetryEnv from TestMain")
}

func TestTelemetryIsolationGuardRecognizesTheClass(t *testing.T) {
	const loader = `package server
import "github.com/Victoroide/quarry-rag/internal/config"
func run() { _, _ = config.Load() }
`
	const isolated = `package server
import (
	"os"
	"testing"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)
func TestMain(m *testing.M) {
	testutil.ClearTelemetryEnv()
	os.Exit(m.Run())
}
`
	for name, tc := range map[string]struct {
		files       map[string]string
		wantMissing []string
		wantCovered []string
	}{
		"loader without TestMain": {
			files:       map[string]string{"cmd/a/main.go": loader, "cmd/a/main_test.go": "package server\n"},
			wantMissing: []string{"cmd/a"}, wantCovered: []string{"cmd/a"},
		},
		"TestMain in another file of the package": {
			files:       map[string]string{"cmd/a/main.go": loader, "cmd/a/main_test.go": "package server\n", "cmd/a/setup_test.go": isolated},
			wantCovered: []string{"cmd/a"},
		},
		"TestMain that does not clear": {
			files: map[string]string{"cmd/a/main.go": loader, "cmd/a/main_test.go": "package server\nimport (\"os\"; \"testing\")\nfunc TestMain(m *testing.M) { os.Exit(m.Run()) }\n"},

			wantMissing: []string{"cmd/a"}, wantCovered: []string{"cmd/a"},
		},
		"clearing outside TestMain": {
			files: map[string]string{"cmd/a/main.go": loader, "cmd/a/main_test.go": "package server\nimport (\"testing\"; \"github.com/Victoroide/quarry-rag/internal/testutil\")\nfunc TestOther(t *testing.T) { testutil.ClearTelemetryEnv() }\n"},

			wantMissing: []string{"cmd/a"}, wantCovered: []string{"cmd/a"},
		},
		"aliased config import": {
			files: map[string]string{
				"x/a_test.go": "package x\nimport cfg \"" + configImportPath + "\"\nfunc f() { cfg.Load() }\n",
			},
			wantMissing: []string{"x"}, wantCovered: []string{"x"},
		},
		"config package calls its own Load": {
			files:       map[string]string{"internal/config/c.go": "package config\nfunc Load() {}\n", "internal/config/c_test.go": "package config\nfunc f() { Load() }\n"},
			wantMissing: []string{"internal/config"}, wantCovered: []string{"internal/config"},
		},
		"another package's Load is not config.Load": {
			files: map[string]string{"y/a_test.go": "package y\nimport \"example.com/other/config\"\nfunc f() { config.Load() }\n"},
		},
		"test sets an OTEL variable": {
			files:       map[string]string{"internal/tracing/t_test.go": "package tracing\nfunc f(t interface{ Setenv(string, string) }) { t.Setenv(\"OTEL_TRACES_EXPORTER\", \"otlp\") }\n"},
			wantMissing: []string{"internal/tracing"}, wantCovered: []string{"internal/tracing"},
		},
		"test reads a LANGSMITH variable": {
			files:       map[string]string{"z/t_test.go": "package z\nimport \"os\"\nvar _ = os.Getenv(\"LANGSMITH_API_KEY\")\n"},
			wantMissing: []string{"z"}, wantCovered: []string{"z"},
		},
		"non-test file naming a variable is not enough": {
			files: map[string]string{"internal/tracing/t.go": "package tracing\nimport \"os\"\nvar _ = os.Getenv(\"OTEL_TRACES_EXPORTER\")\n", "internal/tracing/t_test.go": "package tracing\n"},
		},
		"a variable name outside an environment call is not enough": {
			files: map[string]string{"internal/tracing/t_test.go": "package tracing\nvar names = []string{\"OTEL_TRACES_EXPORTER\"}\n"},
		},
		"loader without tests": {
			files: map[string]string{"scripts/job/main.go": loader},
		},
		"nested module is skipped": {
			files: map[string]string{"tools/d/go.mod": "module d\n", "tools/d/a_test.go": "package d\nimport \"" + configImportPath + "\"\nfunc f() { config.Load() }\n"},
		},
		"testdata is skipped": {
			files: map[string]string{"a/testdata/x_test.go": "package x\nimport \"" + configImportPath + "\"\nfunc f() { config.Load() }\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{"go.mod": {Data: []byte("module root\n")}}
			for file, body := range tc.files {
				fsys[file] = &fstest.MapFile{Data: []byte(body)}
			}
			missing, covered, err := findPackagesWithoutTelemetryIsolation(fsys)
			require.NoError(t, err)
			require.Equal(t, tc.wantMissing, missing)
			require.Equal(t, tc.wantCovered, covered)
		})
	}
}

// findPackagesWithoutTelemetryIsolation returns the directories that have test
// files and load configuration but do not clear the telemetry environment in
// TestMain, and every directory the guard covers.
func findPackagesWithoutTelemetryIsolation(fsys fs.FS) (missing, covered []string, err error) {
	type pkg struct {
		hasTests, loads, namesVariable, isolates bool
	}
	packages := map[string]*pkg{}
	err = fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			base := path.Base(name)
			if name != "." && (base == ".git" || base == "testdata" || base == "vendor" || strings.HasPrefix(base, "_")) {
				return fs.SkipDir
			}
			if name != "." {
				if _, statErr := fs.Stat(fsys, path.Join(name, "go.mod")); statErr == nil {
					return fs.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		source, readErr := fs.ReadFile(fsys, name)
		if readErr != nil {
			return readErr
		}
		file, parseErr := parser.ParseFile(token.NewFileSet(), name, source, parser.SkipObjectResolution)
		if parseErr != nil {
			return parseErr
		}
		dir := path.Dir(name)
		p := packages[dir]
		if p == nil {
			p = &pkg{}
			packages[dir] = p
		}
		isTest := strings.HasSuffix(name, "_test.go")
		p.hasTests = p.hasTests || isTest
		p.loads = p.loads || callsConfigLoad(file, dir)
		p.namesVariable = p.namesVariable || (isTest && namesTelemetryVariable(file))
		p.isolates = p.isolates || (isTest && testMainClearsTelemetryEnv(file))
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for dir, p := range packages {
		if !p.hasTests || (!p.loads && !p.namesVariable) {
			continue
		}
		covered = append(covered, dir)
		if !p.isolates {
			missing = append(missing, dir)
		}
	}
	slices.Sort(covered)
	slices.Sort(missing)
	return missing, covered, nil
}

// importName returns the name a file gives an import path, or "" when it does
// not import it or imports it only for side effects.
func importName(file *ast.File, importPath string) string {
	for _, spec := range file.Imports {
		value, err := strconv.Unquote(spec.Path.Value)
		if err != nil || value != importPath {
			continue
		}
		if spec.Name != nil {
			if spec.Name.Name == "_" || spec.Name.Name == "." {
				return ""
			}
			return spec.Name.Name
		}
		return path.Base(importPath)
	}
	return ""
}

func callsConfigLoad(file *ast.File, dir string) bool {
	alias := importName(file, configImportPath)
	inConfig := path.Clean(dir) == "internal/config" && file.Name.Name == "config"
	found := false
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if x, ok := fun.X.(*ast.Ident); ok && alias != "" && x.Name == alias && fun.Sel.Name == "Load" {
				found = true
			}
		case *ast.Ident:
			if inConfig && fun.Name == "Load" {
				found = true
			}
		}
		return !found
	})
	return found
}

// namesTelemetryVariable reports whether the file reads or sets an OTEL_ or
// LANGSMITH_ variable by passing its name to Setenv, Getenv, LookupEnv or
// Unsetenv.
func namesTelemetryVariable(file *ast.File) bool {
	found := false
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || found || len(call.Args) == 0 {
			return !found
		}
		var name string
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			name = fun.Sel.Name
		case *ast.Ident:
			name = fun.Name
		}
		if !slices.Contains([]string{"Setenv", "Getenv", "LookupEnv", "Unsetenv"}, name) {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(lit.Value)
		if err == nil && (strings.HasPrefix(value, "OTEL_") || strings.HasPrefix(value, "LANGSMITH_")) {
			found = true
		}
		return !found
	})
	return found
}

func testMainClearsTelemetryEnv(file *ast.File) bool {
	alias := importName(file, testutilImportPath)
	if alias == "" {
		return false
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "TestMain" || fn.Body == nil {
			continue
		}
		found := false
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return !found
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "ClearTelemetryEnv" {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == alias {
					found = true
				}
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}
