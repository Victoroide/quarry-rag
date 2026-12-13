package unit

import (
	"bytes"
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
// files and in the non-test files of test helper packages, including swaps made
// through a stored reference to the standard logger. Direct restores leave log
// writing into a finished test's buffer.
func TestTestsSwapTheDefaultLoggerThroughTestutil(t *testing.T) {
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, root.Close())
	}()

	findings, checked, err := findDirectDefaultLoggerSwaps(root.FS())
	require.NoError(t, err)
	if checked < 50 {
		t.Fatalf("found only %d Go test and helper files; the walk does not cover the repository", checked)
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
			name: "short variable alias",
			source: `package p
import "log"
func f(w any) {
	l := log.Default()
	l.SetOutput(w)
	l.SetFlags(0)
}
`,
			want: []string{
				"sample_test.go:5: direct log.Default().SetOutput through l",
				"sample_test.go:6: direct log.Default().SetFlags through l",
			},
		},
		{
			name: "var declaration alias",
			source: `package p
import "log"
func f(w any) {
	var l = log.Default()
	l.SetOutput(w)
}
`,
			want: []string{"sample_test.go:5: direct log.Default().SetOutput through l"},
		},
		{
			name: "var declaration alias in a group with a typed name",
			source: `package p
import "log"
func f(w any) {
	var (
		n int
		l, k = log.Default(), 1
	)
	l.SetOutput(w)
	_, _ = n, k
}
`,
			want: []string{"sample_test.go:8: direct log.Default().SetOutput through l"},
		},
		{
			name: "assignment alias",
			source: `package p
import "log"
func f() {
	var l *log.Logger
	l = log.Default()
	l.SetFlags(0)
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetFlags through l"},
		},
		{
			name: "multi assignment aliases only the default logger",
			source: `package p
import "log"
type fake struct{}
func (fake) SetOutput(any) {}
func f(w any) {
	l, x := log.Default(), fake{}
	l.SetOutput(w)
	x.SetOutput(w)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetOutput through l"},
		},
		{
			name: "multi assignment with a call on the right does not alias",
			source: `package p
import "log"
func pair() (*log.Logger, int) { return nil, 0 }
func f(w any) {
	l, _ := pair()
	l.SetOutput(w)
}
`,
		},
		{
			name: "transitive copy",
			source: `package p
import "log"
func f(w any) {
	l := log.Default()
	m := l
	var n = m
	n.SetOutput(w)
	m.SetFlags(0)
}
`,
			want: []string{
				"sample_test.go:7: direct log.Default().SetOutput through n",
				"sample_test.go:8: direct log.Default().SetFlags through m",
			},
		},
		{
			name: "copy written before the alias in source order",
			source: `package p
import "log"
func f(w any) {
	var m *log.Logger
	var l *log.Logger
	m = l
	l = log.Default()
	m.SetOutput(w)
}
`,
			want: []string{"sample_test.go:8: direct log.Default().SetOutput through m"},
		},
		{
			name: "package level alias",
			source: `package p
import "log"
var std = log.Default()
func f(w any) { std.SetOutput(w) }
`,
			want: []string{"sample_test.go:4: direct log.Default().SetOutput through std"},
		},
		{
			name: "package level alias in a group",
			source: `package p
import "log"
var (
	a, std = 1, log.Default()
	copyOfStd = std
)
func f(w any) { copyOfStd.SetFlags(0); a++ }
`,
			want: []string{"sample_test.go:7: direct log.Default().SetFlags through copyOfStd"},
		},
		{
			name: "alias used in a closure",
			source: `package p
import "log"
func f(w any) {
	l := log.Default()
	go func() {
		l.SetOutput(w)
	}()
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through l"},
		},
		{
			name: "alias assigned inside a closure",
			source: `package p
import "log"
func f(w any) {
	func() {
		l := log.Default()
		l.SetOutput(w)
	}()
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through l"},
		},
		{
			name: "alias from an if init statement",
			source: `package p
import "log"
func f(w any) {
	if l := log.Default(); l != nil {
		l.SetOutput(w)
	}
}
`,
			want: []string{"sample_test.go:5: direct log.Default().SetOutput through l"},
		},
		{
			name: "method value through an alias",
			source: `package p
import "log"
func f() {
	l := log.Default()
	_ = l.SetOutput
}
`,
			want: []string{"sample_test.go:5: direct log.Default().SetOutput through l"},
		},
		{
			name: "parenthesized alias",
			source: `package p
import "log"
func f() {
	l := log.Default()
	(l).SetFlags(0)
	((l)).SetFlags(0)
}
`,
			want: []string{
				"sample_test.go:5: direct log.Default().SetFlags through l",
				"sample_test.go:6: direct log.Default().SetFlags through l",
			},
		},
		{
			name: "parenthesized default call as the alias source",
			source: `package p
import "log"
func f() {
	l := (log.Default())
	l.SetFlags(0)
}
`,
			want: []string{"sample_test.go:5: direct log.Default().SetFlags through l"},
		},
		{
			name: "aliased import of log",
			source: `package p
import stdlog "log"
func f(w any) {
	l := stdlog.Default()
	l.SetOutput(w)
}
`,
			want: []string{"sample_test.go:5: direct log.Default().SetOutput through l"},
		},
		{
			name: "alias set in one function and a same name in another",
			source: `package p
import "log"
type fake struct{}
func (fake) SetOutput(any) {}
func f() { l := log.Default(); _ = l }
func g(l fake) { l.SetOutput(nil) }
`,
		},
		{
			name: "package level alias is not shadowed by a parameter in the parser only check",
			source: `package p
import "log"
type fake struct{}
func (fake) SetOutput(any) {}
var l = log.Default()
func g(l fake) { l.SetOutput(nil) }
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through l"},
		},
		{
			name: "logger made with log.New is not the default logger",
			source: `package p
import (
	"io"
	"log"
)
func f(w io.Writer) {
	l := log.New(w, "", 0)
	l.SetOutput(w)
	l.SetFlags(0)
}
`,
		},
		{
			name: "alias reads only",
			source: `package p
import "log"
func f() {
	l := log.Default()
	_ = l.Writer()
	_ = l.Flags()
	l.Println("x")
}
`,
		},
		{
			name: "default call with arguments is not the default logger",
			source: `package p
import "log"
type fake struct{}
func (fake) SetOutput(any) {}
func f() {
	l := log.Default(1)
	l.SetOutput(nil)
}
`,
		},
		{
			name: "local Default function without a log import",
			source: `package p
type fake struct{}
func (fake) SetOutput(any) {}
func Default() fake { return fake{} }
func f() { l := Default(); l.SetOutput(nil) }
`,
		},
		{
			name: "default logger of another package with a log import elsewhere",
			source: `package p
import "log"
type fake struct{}
func (fake) SetOutput(any) {}
var x = other.Default()
func f() { _ = log.Flags(); x.SetOutput(nil) }
`,
		},
		{
			name: "name reused after the alias is reported conservatively",
			source: `package p
import "log"
type fake struct{}
func (fake) SetOutput(any) {}
func f() {
	l := log.Default()
	_ = l
	{
		l := fake{}
		l.SetOutput(nil)
	}
}
`,
			want: []string{"sample_test.go:10: direct log.Default().SetOutput through l"},
		},
		{
			name: "alias named like the log import is left to the package rule",
			source: `package p
import "log"
func f() {
	log := log.Default()
	log.SetOutput(nil)
}
`,
			want: []string{"sample_test.go:5: direct log.SetOutput"},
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
		swapWithTesting := []byte("package p\nimport (\n\t\"log/slog\"\n\t\"testing\"\n)\nvar _ testing.TB\nfunc f() { slog.SetDefault(slog.Default()) }\n")
		findings, checked, err := findDirectDefaultLoggerSwaps(fstest.MapFS{
			".git/ignored_test.go":                   {Data: swap},
			"vendor/mod/ignored_test.go":             {Data: swap},
			"testdata/ignored_test.go":               {Data: swap},
			"nested/.git":                            {},
			"nested/ignored_test.go":                 {Data: swap},
			"internal/testutil/logger.go":            {Data: swapWithTesting},
			"internal/testutil/logger_test.go":       {Data: swap},
			"internal/testutil/pgtest/bad_test.go":   {Data: swap},
			"internal/testutil/pgtest/helper.go":     {Data: swap},
			"internal/testutil/pineconetest/http.go": {Data: swap},
			"test/integration/helpers.go":            {Data: swap},
			"internal/report/helper.go":              {Data: swapWithTesting},
			"internal/report/service.go":             {Data: swap},
			".github/scripts/testreport/bad_test.go": {Data: swap},
			".github/scripts/testreport/main.go":     {Data: swap},
			"cmd/server/main.go":                     {Data: swap},
			"internal/api/clean_test.go":             {Data: []byte("package api\n")},
			"internal/api/readme.txt":                {Data: swap},
		})
		require.NoError(t, err)
		require.Equal(t, 7, checked)
		require.Equal(t, []string{
			".github/scripts/testreport/bad_test.go:3: direct slog.SetDefault",
			"internal/report/helper.go:7: direct slog.SetDefault",
			"internal/testutil/pgtest/bad_test.go:3: direct slog.SetDefault",
			"internal/testutil/pgtest/helper.go:3: direct slog.SetDefault",
			"internal/testutil/pineconetest/http.go:3: direct slog.SetDefault",
			"test/integration/helpers.go:3: direct slog.SetDefault",
		}, findings)
	})

	t.Run("helper parse errors fail the walk", func(t *testing.T) {
		for name, files := range map[string]fstest.MapFS{
			"directory rule": {"internal/testutil/pgtest/broken.go": {Data: []byte("package p\nfunc (\n")}},
			"test directory": {"test/integration/broken.go": {Data: []byte("package p\nfunc (\n")}},
			"import rule":    {"internal/broken/helper.go": {Data: []byte("package p\nimport \"testing\"\nfunc (\n")}},
			"broken imports": {"internal/broken/helper.go": {Data: []byte("package p\nimport (\n")}},
		} {
			t.Run(name, func(t *testing.T) {
				_, _, err := findDirectDefaultLoggerSwaps(files)
				require.Error(t, err)
			})
		}
	})
}

func FuzzDetectDirectDefaultLoggerSwaps(f *testing.F) {
	for _, seed := range []string{
		"package p\nimport \"log\"\nfunc f(w any) { l := log.Default(); m := l; m.SetOutput(w); (l).SetFlags(0) }\n",
		"package p\nimport stdlog \"log\"\nvar std, n = stdlog.Default(), 1\nfunc f() { go func() { std.SetFlags(n) }() }\n",
		"package p\nimport (\n\t. \"log\"\n\t\"log/slog\"\n)\nfunc f() { slog.SetDefault(nil) }\n",
		"package p\nimport \"log\"\nfunc f() { if l := log.Default(); l != nil { _ = l.SetOutput } }\n",
		"package p\nimport \"log\"\nfunc f() { log := log.Default(); log.SetOutput(nil) }\n",
		"package p\nimport \"log\"\nfunc f() { var a, b, c = b, c, a; a.SetOutput(nil) }\n",
		"package p\nimport \"log\"\nfunc f() { l, _ := log.Default(), 1; l.SetFlags(0) }\n",
		"", "package", "package p\nimport \"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, source []byte) {
		findings, err := detectDirectDefaultLoggerSwaps("sample_test.go", source)
		if err != nil {
			require.Nil(t, findings)
			return
		}
		lines := bytes.Count(source, []byte{'\n'}) + 1
		previous := 0
		for _, finding := range findings {
			var line int
			_, scanErr := fmt.Sscanf(finding, "sample_test.go:%d:", &line)
			require.NoError(t, scanErr, "finding %q", finding)
			require.GreaterOrEqual(t, line, previous, "findings are in source order: %q", finding)
			require.LessOrEqual(t, line, lines, "finding %q", finding)
			previous = line
		}
		again, againErr := detectDirectDefaultLoggerSwaps("sample_test.go", source)
		require.NoError(t, againErr)
		require.Equal(t, findings, again)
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
		if !strings.HasSuffix(name, ".go") || path.Dir(name) == "internal/testutil" {
			return nil
		}
		data, readErr := fs.ReadFile(repository, name)
		if readErr != nil {
			return readErr
		}
		if !strings.HasSuffix(name, "_test.go") {
			helper, helperErr := isTestHelperFile(name, data)
			if helperErr != nil {
				return helperErr
			}
			if !helper {
				return nil
			}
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

// isTestHelperFile reports whether a non-test Go file belongs to a package that
// only tests compile: a file below a subpackage of internal/testutil or below
// test/, or any file that imports "testing". The imports-only parse keeps the
// walk cheap for the production files it has to rule out.
func isTestHelperFile(name string, src []byte) (bool, error) {
	if strings.HasPrefix(name, "internal/testutil/") || strings.HasPrefix(name, "test/") {
		return true, nil
	}
	file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
	if err != nil {
		return false, err
	}
	for _, spec := range file.Imports {
		importPath, unquoteErr := strconv.Unquote(spec.Path.Value)
		if unquoteErr != nil {
			return false, unquoteErr
		}
		if importPath == "testing" {
			return true, nil
		}
	}
	return false, nil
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

	var fileAliases map[string]bool
	if len(logNames) > 0 {
		fileAliases = packageLevelAliases(file, logNames)
	}

	for _, decl := range file.Decls {
		aliases := fileAliases
		if len(logNames) > 0 {
			aliases = localAliases(decl, logNames, fileAliases)
		}
		ast.Inspect(decl, func(node ast.Node) bool {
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
				if aliases[ident.Name] && (sel.Sel.Name == "SetOutput" || sel.Sel.Name == "SetFlags") {
					findings = append(findings, fmt.Sprintf("%s:%d: direct log.Default().%s through %s", filename, line, sel.Sel.Name, ident.Name))
					return true
				}
			}
			if (sel.Sel.Name == "SetOutput" || sel.Sel.Name == "SetFlags") && isLogDefaultCall(target, logNames) {
				findings = append(findings, fmt.Sprintf("%s:%d: direct log.Default().%s", filename, line, sel.Sel.Name))
			}
			return true
		})
	}

	return findings, nil
}

// packageLevelAliases returns the package-level variables that hold the
// standard logger, directly or through copies of another such variable. The
// check is by name and needs no type information.
func packageLevelAliases(file *ast.File, logNames map[string]bool) map[string]bool {
	aliases := map[string]bool{}
	for grew := true; grew; {
		grew = false
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok && trackValueSpec(value, logNames, aliases) {
					grew = true
				}
			}
		}
	}
	return aliases
}

// localAliases extends the package-level aliases with the identifiers that a
// top-level declaration assigns from log.Default() or from another alias. It
// repeats until the set stops growing, so copies written before the original
// assignment in source order are still followed.
func localAliases(decl ast.Decl, logNames, packageAliases map[string]bool) map[string]bool {
	aliases := make(map[string]bool, len(packageAliases))
	for name := range packageAliases {
		aliases[name] = true
	}
	for grew := true; grew; {
		grew = false
		ast.Inspect(decl, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				if len(node.Lhs) != len(node.Rhs) {
					return true
				}
				for i, lhs := range node.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok && trackAlias(ident, node.Rhs[i], logNames, aliases) {
						grew = true
					}
				}
			case *ast.ValueSpec:
				if trackValueSpec(node, logNames, aliases) {
					grew = true
				}
			}
			return true
		})
	}
	return aliases
}

func trackValueSpec(spec *ast.ValueSpec, logNames, aliases map[string]bool) (grew bool) {
	if len(spec.Names) != len(spec.Values) {
		return false
	}
	for i, ident := range spec.Names {
		if trackAlias(ident, spec.Values[i], logNames, aliases) {
			grew = true
		}
	}
	return grew
}

// trackAlias records name as an alias when value is log.Default() or an
// existing alias. A name that is also the log import stays with the package
// identifier rule, and the blank identifier holds nothing.
func trackAlias(name *ast.Ident, value ast.Expr, logNames, aliases map[string]bool) bool {
	if name.Name == "_" || logNames[name.Name] || aliases[name.Name] {
		return false
	}
	value = unwrapParens(value)
	isAlias := isLogDefaultCall(value, logNames)
	if source, ok := value.(*ast.Ident); ok {
		isAlias = aliases[source.Name]
	}
	if !isAlias {
		return false
	}
	aliases[name.Name] = true
	return true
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
