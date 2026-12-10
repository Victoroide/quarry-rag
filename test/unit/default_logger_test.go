package unit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

// TestTestsSwapTheDefaultLoggerThroughTestutil rejects direct swaps of the
// default slog logger or the standard log package's output and flags in test
// files. Direct restores leave log writing into a finished test's buffer.
func TestTestsSwapTheDefaultLoggerThroughTestutil(t *testing.T) {
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, root.Close())
	}()

	findings, checked, err := findDirectDefaultLoggerSwaps(root.FS())
	require.NoError(t, err)
	if checked < 50 {
		t.Fatalf("found only %d Go test files; the walk does not cover the repository", checked)
	}
	require.Empty(t, findings, "swap the default logger through internal/testutil")
}

func TestDefaultLoggerSwapDetector(t *testing.T) {
	for _, tt := range []struct {
		name   string
		source string
		want   []string
	}{
		{
			name: "no log or slog imports",
			source: `package p
type fake struct{}
func (fake) SetDefault(any) {}
func (fake) SetOutput(any) {}
func (fake) SetFlags(int) {}
func f(x fake) { x.SetDefault(nil); x.SetOutput(nil); x.SetFlags(0) }
`,
		},
		{
			name: "flag set output alongside log import",
			source: `package p
import (
	"flag"
	"io"
	"log"
)
func f() {
	_ = log.Flags()
	flag.NewFlagSet("x", flag.ContinueOnError).SetOutput(io.Discard)
}
`,
		},
		{
			name: "blank imports allowed",
			source: `package p
import (
	_ "log"
	_ "log/slog"
)
`,
		},
		{
			name: "reading log.Default without mutating allowed",
			source: `package p
import "log"
func f() { _ = log.Default().Writer() }
`,
		},
		{
			name: "direct slog.SetDefault call",
			source: `package p
import "log/slog"
func f() { slog.SetDefault(slog.Default()) }
`,
			want: []string{"sample_test.go:3: direct slog.SetDefault"},
		},
		{
			name: "direct log.SetOutput and log.SetFlags calls",
			source: `package p
import (
	"io"
	"log"
)
func f() {
	log.SetOutput(io.Discard)
	log.SetFlags(0)
}
`,
			want: []string{
				"sample_test.go:7: direct log.SetOutput",
				"sample_test.go:8: direct log.SetFlags",
			},
		},
		{
			name: "aliased imports",
			source: `package p
import (
	stdlog "log"
	stdslog "log/slog"
)
func f() {
	stdslog.SetDefault(stdslog.Default())
	stdlog.SetOutput(stdlog.Writer())
	stdlog.SetFlags(stdlog.Flags())
}
`,
			want: []string{
				"sample_test.go:7: direct slog.SetDefault",
				"sample_test.go:8: direct log.SetOutput",
				"sample_test.go:9: direct log.SetFlags",
			},
		},
		{
			name: "function and method values",
			source: `package p
import (
	stdlog "log"
	"log/slog"
)
func f() {
	_ = slog.SetDefault
	_ = stdlog.SetOutput
	_ = stdlog.SetFlags
	_ = stdlog.Default().SetOutput
	_ = (stdlog.Default()).SetFlags
}
`,
			want: []string{
				"sample_test.go:7: direct slog.SetDefault",
				"sample_test.go:8: direct log.SetOutput",
				"sample_test.go:9: direct log.SetFlags",
				"sample_test.go:10: direct log.Default().SetOutput",
				"sample_test.go:11: direct log.Default().SetFlags",
			},
		},
		{
			name: "log.Default method calls",
			source: `package p
import (
	"io"
	"log"
)
func f() {
	log.Default().SetOutput(io.Discard)
	log.Default().SetFlags(0)
}
`,
			want: []string{
				"sample_test.go:7: direct log.Default().SetOutput",
				"sample_test.go:8: direct log.Default().SetFlags",
			},
		},
		{
			name: "dot import of log",
			source: `package p
import . "log"
func f() { _ = Flags() }
`,
			want: []string{`sample_test.go:2: dot import of "log"`},
		},
		{
			name: "dot import of log/slog",
			source: `package p
import . "log/slog"
func f() { _ = Default() }
`,
			want: []string{`sample_test.go:2: dot import of "log/slog"`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := detectDirectDefaultLoggerSwaps("sample_test.go", []byte(tt.source))
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}

	t.Run("walk includes hidden directories and exempts internal/testutil only", func(t *testing.T) {
		swap := []byte("package p\nimport \"log/slog\"\nfunc f() { slog.SetDefault(slog.Default()) }\n")
		findings, checked, err := findDirectDefaultLoggerSwaps(fstest.MapFS{
			".git/ignored_test.go":                   {Data: swap},
			"vendor/mod/ignored_test.go":             {Data: swap},
			"testdata/ignored_test.go":               {Data: swap},
			"nested/.git":                            {},
			"nested/ignored_test.go":                 {Data: swap},
			"internal/testutil/logger_test.go":       {Data: swap},
			"internal/testutil/pgtest/bad_test.go":   {Data: swap},
			".github/scripts/testreport/bad_test.go": {Data: swap},
			"cmd/server/main.go":                     {Data: swap},
			"internal/api/clean_test.go":             {Data: []byte("package api\n")},
		})
		require.NoError(t, err)
		require.Equal(t, 3, checked)
		require.Equal(t, []string{
			".github/scripts/testreport/bad_test.go:3: direct slog.SetDefault",
			"internal/testutil/pgtest/bad_test.go:3: direct slog.SetDefault",
		}, findings)
	})
}

func findDirectDefaultLoggerSwaps(repository fs.FS) (findings []string, checked int, err error) {
	err = fs.WalkDir(repository, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if base := entry.Name(); base == ".git" || base == "vendor" || base == "testdata" || base == "node_modules" {
				return fs.SkipDir
			}
			if name != "." {
				_, statErr := fs.Stat(repository, path.Join(name, ".git"))
				switch {
				case statErr == nil:
					return fs.SkipDir
				case !os.IsNotExist(statErr):
					return statErr
				}
			}
			return nil
		}
		if !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		if path.Dir(name) == "internal/testutil" {
			return nil
		}
		data, readErr := fs.ReadFile(repository, name)
		if readErr != nil {
			return readErr
		}
		checked++
		fileFindings, parseErr := detectDirectDefaultLoggerSwaps(name, data)
		if parseErr != nil {
			return parseErr
		}
		findings = append(findings, fileFindings...)
		return nil
	})
	return findings, checked, err
}

func detectDirectDefaultLoggerSwaps(filename string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}

	logNames := map[string]bool{}
	slogNames := map[string]bool{}
	var findings []string

	for _, spec := range file.Imports {
		importPath, unquoteErr := strconv.Unquote(spec.Path.Value)
		if unquoteErr != nil {
			return nil, unquoteErr
		}
		if importPath != "log" && importPath != "log/slog" {
			continue
		}
		localName := path.Base(importPath)
		if spec.Name != nil {
			switch spec.Name.Name {
			case "_":
				continue
			case ".":
				findings = append(findings, fmt.Sprintf("%s:%d: dot import of %q", filename, fset.Position(spec.Pos()).Line, importPath))
				continue
			default:
				localName = spec.Name.Name
			}
		}
		if importPath == "log" {
			logNames[localName] = true
		} else {
			slogNames[localName] = true
		}
	}

	if len(logNames) == 0 && len(slogNames) == 0 {
		return findings, nil
	}

	ast.Inspect(file, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		line := fset.Position(sel.Sel.Pos()).Line
		target := unwrapParens(sel.X)
		if ident, ok := target.(*ast.Ident); ok {
			if slogNames[ident.Name] && sel.Sel.Name == "SetDefault" {
				findings = append(findings, fmt.Sprintf("%s:%d: direct slog.SetDefault", filename, line))
				return true
			}
			if logNames[ident.Name] && (sel.Sel.Name == "SetOutput" || sel.Sel.Name == "SetFlags") {
				findings = append(findings, fmt.Sprintf("%s:%d: direct log.%s", filename, line, sel.Sel.Name))
				return true
			}
		}
		if (sel.Sel.Name == "SetOutput" || sel.Sel.Name == "SetFlags") && isLogDefaultCall(target, logNames) {
			findings = append(findings, fmt.Sprintf("%s:%d: direct log.Default().%s", filename, line, sel.Sel.Name))
		}
		return true
	})

	return findings, nil
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}

func isLogDefaultCall(expr ast.Expr, logNames map[string]bool) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Default" {
		return false
	}
	ident, ok := unwrapParens(sel.X).(*ast.Ident)
	return ok && logNames[ident.Name]
}
