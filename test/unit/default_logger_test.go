package unit

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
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

// TestTestsSwapTheDefaultLoggerThroughTestutil rejects direct swaps of the
// default slog logger or the standard log package's output and flags in test
// files and in the non-test files of test helper packages. Direct restores leave
// log writing into a finished test's buffer.
//
// The guard also follows the standard logger through the places a package
// stores it: a package-level variable (assigned in any file or function), a
// struct field, an embedded *log.Logger whose promoted methods are called,
// whether a composite literal or a later assignment to the embedded field sets
// it, and the result of a function or method. A holder declared in any file of
// a package is known to every other file of that package, and the walk parses
// the files without type information, so names are matched and a reused name is
// reported conservatively.
//
// Known limits, each of which would need type information: a holder exported by
// another package, loggers kept in slices, maps, channels or interfaces, loggers
// passed as arguments to a function that swaps them, function values stored in
// variables, structs that embed a struct that embeds the logger, and an embedded
// logger set through an index expression.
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
			name: "struct field set in a keyed literal",
			source: `package p
import "log"
type helper struct{ logger *log.Logger }
func f(w any) {
	h := helper{logger: log.Default()}
	h.logger.SetOutput(w)
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through h.logger"},
		},
		{
			name: "struct field set by assignment",
			source: `package p
import "log"
type helper struct{ logger *log.Logger }
func f(w any) {
	var h helper
	h.logger = log.Default()
	h.logger.SetFlags(0)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetFlags through h.logger"},
		},
		{
			name: "struct field set from a logger that is not the default",
			source: `package p
import (
	"io"
	"log"
)
type helper struct{ logger *log.Logger }
func f(w io.Writer) {
	h := helper{logger: log.New(w, "", 0)}
	h.logger.SetOutput(w)
}
`,
		},
		{
			name: "function result",
			source: `package p
import "log"
func std() *log.Logger { return log.Default() }
func f() { std().SetFlags(0) }
`,
			want: []string{"sample_test.go:4: direct log.Default().SetFlags through std()"},
		},
		{
			name: "function result assigned with an error",
			source: `package p
import "log"
func newLogger() (*log.Logger, error) { return log.Default(), nil }
func f() {
	l, err := newLogger()
	_ = err
	l.SetFlags(0)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetFlags through l"},
		},
		{
			name: "method result",
			source: `package p
import "log"
type helper struct{}
func (helper) get() *log.Logger { return log.Default() }
func f(h helper, w any) { h.get().SetOutput(w) }
`,
			want: []string{"sample_test.go:5: direct log.Default().SetOutput through h.get()"},
		},
		{
			name: "embedded logger with a promoted method",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f(w any) {
	h := helper{Logger: log.Default()}
	h.SetOutput(w)
	h.Logger.SetFlags(0)
}
`,
			want: []string{
				"sample_test.go:6: direct log.Default().SetOutput through h",
				"sample_test.go:7: direct log.Default().SetFlags through h.Logger",
			},
		},
		{
			name: "embedded logger set from log.New",
			source: `package p
import (
	"io"
	"log"
)
type helper struct{ *log.Logger }
func f(w io.Writer) {
	h := helper{log.New(w, "", 0)}
	h.SetOutput(w)
}
`,
		},
		{
			name: "embedded logger assigned after declaration",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f(w any) {
	var h helper
	h.Logger = log.Default()
	h.SetOutput(w)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetOutput through h"},
		},
		{
			name: "embedded logger assigned through a pointer",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f() {
	h := &helper{}
	h.Logger = log.Default()
	h.SetFlags(0)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetFlags through h"},
		},
		{
			name: "embedded logger assigned through a dereference",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f(w any) {
	p := &helper{}
	(*p).Logger = log.Default()
	p.SetOutput(w)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetOutput through p"},
		},
		{
			name: "embedded logger assigned in parentheses",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f(w any) {
	var h helper
	(h).Logger = log.Default()
	h.SetOutput(w)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetOutput through h"},
		},
		{
			name: "embedded logger assigned after the call",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f(w any) {
	var h helper
	h.SetOutput(w)
	h.Logger = log.Default()
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through h"},
		},
		{
			name: "embedded logger assigned from a result pair",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func pair() (*log.Logger, int) { return log.Default(), 0 }
func f(w any) {
	var h helper
	var n int
	h.Logger, n = pair()
	h.SetOutput(w)
	_ = n
}
`,
			want: []string{"sample_test.go:9: direct log.Default().SetOutput through h"},
		},
		{
			name: "embedded logger under an import alias",
			source: `package p
import stdlog "log"
type helper struct{ *stdlog.Logger }
func f(w any) {
	var h helper
	h.Logger = stdlog.Default()
	h.SetOutput(w)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetOutput through h"},
		},
		{
			name: "embedded logger assigned from log.New",
			source: `package p
import (
	"io"
	"log"
)
type helper struct{ *log.Logger }
func f(w io.Writer) {
	var h helper
	h.Logger = log.New(w, "", 0)
	h.SetOutput(w)
}
`,
		},
		{
			name: "named field that is not embedded",
			source: `package p
import "log"
type helper struct{ logger *log.Logger }
func (helper) SetOutput(any) {}
func f(w any) {
	var h helper
	h.logger = log.Default()
	h.SetOutput(w)
}
`,
		},
		{
			name: "named field called Logger",
			source: `package p
import "log"
type other struct{ Logger *log.Logger }
func (other) SetOutput(any) {}
func f(w any) {
	var o other
	o.Logger = log.Default()
	o.SetOutput(w)
	o.Logger.SetOutput(w)
}
`,
			want: []string{"sample_test.go:9: direct log.Default().SetOutput through o.Logger"},
		},
		{
			name: "embedded logger owner named like the log package",
			source: `package p
import stdlog "log"
type helper struct{ *stdlog.Logger }
func f(w any) {
	var log helper
	log.Logger = stdlog.Default()
	log.SetOutput(w)
}
`,
			want: []string{"sample_test.go:7: direct log.Default().SetOutput through log"},
		},
		{
			name: "embedded logger of a nested field",
			source: `package p
import "log"
type helper struct{ *log.Logger }
type outer struct{ h helper }
func f(w any) {
	var s outer
	s.h.Logger = log.Default()
	s.h.SetOutput(w)
}
`,
			want: []string{"sample_test.go:8: direct log.Default().SetOutput through s.h"},
		},
		{
			name: "inline literal with an embedded default logger",
			source: `package p
import "log"
type helper struct{ *log.Logger }
func f(w any) { helper{Logger: log.Default()}.SetOutput(w) }
`,
			want: []string{"sample_test.go:4: direct log.Default().SetOutput through helper{…}"},
		},
		{
			name: "pointer literal with an embedded default logger",
			source: `package p
import stdlog "log"
type helper struct{ *stdlog.Logger }
func f(w any) {
	h := &helper{stdlog.Default()}
	h.SetOutput(w)
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through h"},
		},
		{
			name: "generic struct field",
			source: `package p
import "log"
type helper[T any] struct{ logger *log.Logger }
func f(w any) {
	h := helper[int]{logger: log.Default()}
	h.logger.SetOutput(w)
}
`,
			want: []string{"sample_test.go:6: direct log.Default().SetOutput through h.logger"},
		},
		{
			name: "result named and returned bare",
			source: `package p
import "log"
func std() (l *log.Logger) {
	l = log.Default()
	return
}
func f() { std().SetFlags(0) }
`,
			want: []string{"sample_test.go:7: direct log.Default().SetFlags through std()"},
		},
		{
			name: "result returned through a local alias",
			source: `package p
import "log"
func std() *log.Logger {
	l := log.Default()
	return l
}
func f() { std().SetFlags(0) }
`,
			want: []string{"sample_test.go:7: direct log.Default().SetFlags through std()"},
		},
		{
			name: "package variable assigned in init",
			source: `package p
import "log"
var std *log.Logger
func init() { std = log.Default() }
func f() { std.SetFlags(0) }
`,
			want: []string{"sample_test.go:5: direct log.Default().SetFlags through std"},
		},
		{
			name: "package variable assigned from a function result tuple",
			source: `package p
import "log"
var std *log.Logger
func pair() (int, *log.Logger) { return 0, log.Default() }
func init() { _, std = pair() }
func f() { std.SetFlags(0) }
`,
			want: []string{"sample_test.go:6: direct log.Default().SetFlags through std"},
		},
		{
			name: "function result index mismatch",
			source: `package p
import "log"
type counter int
func (counter) SetFlags(int) {}
func pair() (counter, *log.Logger) { return 0, log.Default() }
func f() {
	l, _ := pair()
	l.SetFlags(0)
}
`,
		},
		{
			name: "return inside a closure does not mark the outer function",
			source: `package p
import (
	"io"
	"log"
)
func f(w io.Writer) *log.Logger {
	g := func() *log.Logger { return log.Default() }
	_ = g
	return log.New(w, "", 0)
}
func h(w io.Writer) { f(w).SetOutput(w) }
`,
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
			"production file": {
				"p/a_test.go": {Data: []byte("package p\n")},
				"p/broken.go": {Data: []byte("package p\nfunc (\n")},
			},
			"production file without tests": {"p/broken.go": {Data: []byte("package p\nfunc (\n")}},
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
		"package p\nimport \"log\"\ntype h struct{ l *log.Logger }\nfunc f(w any) { x := h{l: log.Default()}; x.l.SetOutput(w) }\n",
		"package p\nimport \"log\"\ntype h struct{ a, b int; l *log.Logger }\nfunc f() { x := h{1, 2, log.Default()}; x.l.SetFlags(0) }\n",
		"package p\nimport \"log\"\nfunc std() (int, *log.Logger) { return 0, log.Default() }\nfunc f() { _, l := std(); l.SetFlags(0); std().SetFlags(0) }\n",
		"package p\nimport \"log\"\ntype h struct{ *log.Logger }\nfunc f(w any) { x := &h{log.Default()}; x.SetOutput(w); x.Logger.SetFlags(0); h{Logger: log.Default()}.SetOutput(w) }\n",
		"package p\nimport \"log\"\nvar std *log.Logger\nfunc init() { std = log.Default() }\nfunc (h *t) get() *log.Logger { return std }\nfunc f() { x.get().SetFlags(0) }\n",
		"package p\nimport \"log\"\ntype helper struct{ *log.Logger }\nfunc f(w any) { var h helper; h.Logger = log.Default(); h.SetOutput(w) }\n",
		"package p\nimport \"log\"\ntype helper struct{ *log.Logger }\ntype outer struct{ h helper }\nfunc f(w any) { var s outer; s.h.Logger = log.Default(); s.h.SetOutput(w); p := &helper{}; (*p).Logger = log.Default(); p.SetFlags(0) }\n",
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

func TestDefaultLoggerSwapDetectorAcrossFiles(t *testing.T) {
	for _, tt := range []struct {
		name    string
		files   map[string]string
		checked int
		want    []string
	}{
		{
			name: "package variable stored in a sibling file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nvar std = log.Default()\n",
				"p/a_test.go": "package p\nimport \"io\"\nfunc f(w io.Writer) { std.SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/a_test.go:3: direct log.Default().SetOutput through std"},
		},
		{
			name: "package variable assigned in init of another file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nvar std *log.Logger\nfunc init() { std = log.Default() }\n",
				"p/b_test.go": "package p\nfunc g() { std.SetFlags(0) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetFlags through std"},
		},
		{
			name: "package variable assigned in a function of a test file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nvar std *log.Logger\nfunc use() { std.SetFlags(0) }\n",
				"p/b_test.go": "package p\nimport \"log\"\nfunc setup() { std = log.Default() }\n",
				"p/c_test.go": "package p\nfunc g() { std.SetFlags(0) }\n",
			},
			checked: 2,
			want:    []string{"p/c_test.go:2: direct log.Default().SetFlags through std"},
		},
		{
			name: "copy declared in a file that sorts before the original",
			files: map[string]string{
				"p/a.go":      "package p\nvar cp = std\n",
				"p/b.go":      "package p\nimport \"log\"\nvar std = log.Default()\n",
				"p/c_test.go": "package p\nfunc g(w any) { cp.SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/c_test.go:2: direct log.Default().SetOutput through cp"},
		},
		{
			name: "package struct variable with its embedded logger assigned in init",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ *log.Logger }\nvar h helper\nfunc init() { h.Logger = log.Default() }\n",
				"p/b_test.go": "package p\nfunc g(w any) { h.SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetOutput through h"},
		},
		{
			name: "package struct variable with its embedded logger assigned through a dereference",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ *log.Logger }\nvar h = &helper{}\nfunc init() { (*h).Logger = log.Default() }\n",
				"p/b_test.go": "package p\nfunc g(w any) { h.SetFlags(0) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetFlags through h"},
		},
		{
			name: "struct field with its embedded logger assigned in another file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ *log.Logger }\ntype outer struct{ h helper }\nfunc (o *outer) init() { o.h.Logger = log.Default() }\n",
				"p/b_test.go": "package p\nfunc g(o *outer, w any) { o.h.SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetOutput through o.h"},
		},
		{
			name: "embedded logger assigned in a file that sorts after the struct declaration",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ *log.Logger }\n",
				"p/b_test.go": "package p\nvar h helper\nfunc g(w any) { h.SetOutput(w) }\n",
				"p/c.go":      "package p\nimport \"log\"\nfunc init() { h.Logger = log.Default() }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:3: direct log.Default().SetOutput through h"},
		},
		{
			name: "embedded logger assigned from log.New in another file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ *log.Logger }\nvar h helper\nfunc init() { h.Logger = log.New(nil, \"\", 0) }\n",
				"p/b_test.go": "package p\nfunc g(w any) { h.SetOutput(w) }\n",
			},
			checked: 1,
		},
		{
			name: "embedded logger assigned and called in a production file is not reported",
			files: map[string]string{
				"p/a.go": "package p\nimport \"log\"\ntype helper struct{ *log.Logger }\nvar h helper\nfunc init() { h.Logger = log.Default(); h.SetOutput(nil) }\n",
			},
		},
		{
			name: "holder used in a production file is not reported",
			files: map[string]string{
				"p/a.go": "package p\nimport (\n\t\"io\"\n\t\"log\"\n)\nvar std = log.Default()\nfunc f(w io.Writer) { std.SetOutput(w) }\n",
			},
		},
		{
			name: "external test package does not see the package names",
			files: map[string]string{
				"p/a.go": "package p\nimport \"log\"\nvar std = log.Default()\n",
				"p/a_test.go": "package p_test\ntype fake struct{}\nfunc (fake) SetOutput(any) {}\n" +
					"func g() { std := fake{}; std.SetOutput(nil) }\n",
			},
			checked: 1,
		},
		{
			name: "external test package keeps its own holders",
			files: map[string]string{
				"p/a.go":      "package p\n",
				"p/a_test.go": "package p_test\nimport \"log\"\nvar std = log.Default()\n",
				"p/b_test.go": "package p_test\nfunc g() { std.SetFlags(0) }\n",
			},
			checked: 2,
			want:    []string{"p/b_test.go:2: direct log.Default().SetFlags through std"},
		},
		{
			name: "same package name in another directory is a different package",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nvar std = log.Default()\n",
				"q/a_test.go": "package p\nfunc g() { std.SetFlags(0) }\n",
			},
			checked: 1,
		},
		{
			name: "struct field set in a keyed literal",
			files: map[string]string{
				"p/h_test.go": "package p\nimport \"log\"\ntype h struct{ l *log.Logger }\nfunc f(w any) {\n\tx := h{l: log.Default()}\n\tx.l.SetOutput(w)\n}\n",
			},
			checked: 1,
			want:    []string{"p/h_test.go:6: direct log.Default().SetOutput through x.l"},
		},
		{
			name: "struct field assigned in a method of another file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ l *log.Logger }\nfunc (h *helper) init() { h.l = log.Default() }\n",
				"p/a_test.go": "package p\nfunc f(y helper) { y.l.SetFlags(0) }\n",
			},
			checked: 1,
			want:    []string{"p/a_test.go:2: direct log.Default().SetFlags through y.l"},
		},
		{
			name: "struct field set in a nested selector assignment",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype inner struct{ l *log.Logger }\ntype outer struct{ in inner }\nfunc (o *outer) init() { o.in.l = log.Default() }\n",
				"p/a_test.go": "package p\nfunc f(o outer) { o.in.l.SetFlags(0) }\n",
			},
			checked: 1,
			want:    []string{"p/a_test.go:2: direct log.Default().SetFlags through o.in.l"},
		},
		{
			name: "struct field set in an unkeyed literal with a multi-name field list",
			files: map[string]string{
				"p/h_test.go": "package p\nimport \"log\"\ntype h struct{ a, b int; l *log.Logger }\nfunc f(w any) {\n\tx := h{1, 2, log.Default()}\n\tx.l.SetOutput(w)\n}\n",
			},
			checked: 1,
			want:    []string{"p/h_test.go:6: direct log.Default().SetOutput through x.l"},
		},
		{
			name: "struct declared in another file of the package",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype h struct{ a int; l *log.Logger }\n",
				"p/b_test.go": "package p\nimport \"log\"\nfunc f(w any) {\n\tx := h{1, log.Default()}\n\tx.l.SetOutput(w)\n}\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:5: direct log.Default().SetOutput through x.l"},
		},
		{
			name: "function result",
			files: map[string]string{
				"p/std_test.go": "package p\nimport \"log\"\nfunc std() *log.Logger { return log.Default() }\nfunc f(w any) { std().SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/std_test.go:4: direct log.Default().SetOutput through std()"},
		},
		{
			name: "function result at index one",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nfunc pair() (int, *log.Logger) { return 0, log.Default() }\n",
				"p/b_test.go": "package p\nfunc f() {\n\t_, l := pair()\n\tl.SetFlags(0)\n}\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:4: direct log.Default().SetFlags through l"},
		},
		{
			name: "function result at index zero is not the logger at index one",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nfunc pair() (int, *log.Logger) { return 0, log.Default() }\n",
				"p/b_test.go": "package p\nfunc f() {\n\tl, _ := pair()\n\tl.SetFlags(0)\n}\n",
			},
			checked: 1,
		},
		{
			name: "function result through a returned call",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nfunc pair() (int, *log.Logger) { return 0, log.Default() }\nfunc again() (int, *log.Logger) { return pair() }\n",
				"p/b_test.go": "package p\nfunc f() {\n\t_, l := again()\n\tl.SetFlags(0)\n}\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:4: direct log.Default().SetFlags through l"},
		},
		{
			name: "method result",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{}\nfunc (helper) get() *log.Logger { return log.Default() }\n",
				"p/b_test.go": "package p\nfunc f(h helper, w any) { h.get().SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetOutput through h.get()"},
		},
		{
			name: "return inside a closure does not mark the outer function",
			files: map[string]string{
				"p/a.go": "package p\nimport (\n\t\"io\"\n\t\"log\"\n)\n" +
					"func f(w io.Writer) *log.Logger {\n\tg := func() *log.Logger { return log.Default() }\n\t_ = g\n\treturn log.New(w, \"\", 0)\n}\n",
				"p/b_test.go": "package p\nfunc g(w any) { f(nil).SetOutput(w) }\n",
			},
			checked: 1,
		},
		{
			name: "function result that returns a package variable of another file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\nvar pkgVar = log.Default()\n",
				"p/b_test.go": "package p\nimport \"log\"\nfunc std() *log.Logger { return pkgVar }\nfunc f(w any) { std().SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:4: direct log.Default().SetOutput through std()"},
		},
		{
			name: "function result that returns a stored field",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype helper struct{ l *log.Logger }\nfunc newHelper() helper { return helper{l: log.Default()} }\nfunc (h helper) get() *log.Logger { return h.l }\n",
				"p/b_test.go": "package p\nfunc f(h helper, w any) { h.get().SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetOutput through h.get()"},
		},
		{
			name: "embedded logger with promoted methods",
			files: map[string]string{
				"p/h_test.go": "package p\nimport \"log\"\ntype h struct{ *log.Logger }\nfunc f(w any) {\n\tx := h{log.Default()}\n\tx.SetOutput(w)\n\tx.Logger.SetFlags(0)\n}\n",
			},
			checked: 1,
			want: []string{
				"p/h_test.go:6: direct log.Default().SetOutput through x",
				"p/h_test.go:7: direct log.Default().SetFlags through x.Logger",
			},
		},
		{
			name: "embedded logger declared in another file",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype h struct{ *log.Logger }\n",
				"p/b_test.go": "package p\nimport \"log\"\nfunc f(w any) {\n\tx := h{Logger: log.Default()}\n\tx.SetOutput(w)\n}\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:5: direct log.Default().SetOutput through x"},
		},
		{
			name: "package variable holding a struct with the embedded logger",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype h struct{ *log.Logger }\nvar std = h{Logger: log.Default()}\n",
				"p/b_test.go": "package p\nfunc f(w any) { std.SetOutput(w) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetOutput through std"},
		},
		{
			name: "function result holding a struct with the embedded logger",
			files: map[string]string{
				"p/a.go":      "package p\nimport \"log\"\ntype h struct{ *log.Logger }\nfunc newH() h { return h{log.Default()} }\n",
				"p/b_test.go": "package p\nfunc f(w any) {\n\tx := newH()\n\tx.SetOutput(w)\n}\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:4: direct log.Default().SetOutput through x"},
		},
		{
			name: "embedded logger set from log.New",
			files: map[string]string{
				"p/h_test.go": "package p\nimport (\n\t\"io\"\n\t\"log\"\n)\ntype h struct{ *log.Logger }\nfunc f(w io.Writer) {\n\tx := h{log.New(w, \"\", 0)}\n\tx.SetOutput(w)\n}\n",
			},
			checked: 1,
		},
		{
			name: "struct embedding another type is not a logger holder",
			files: map[string]string{
				"p/h_test.go": "package p\nimport \"log\"\ntype base struct{}\nfunc (base) SetOutput(any) {}\ntype h struct{ base }\nfunc f() {\n\t_ = log.Flags()\n\tx := h{base{}}\n\tx.SetOutput(nil)\n}\n",
			},
			checked: 1,
		},
		{
			name: "aliased log import in the holder file and none in the user file",
			files: map[string]string{
				"p/a.go":      "package p\nimport stdlog \"log\"\nvar std = stdlog.Default()\n",
				"p/b_test.go": "package p\nfunc f() { std.SetOutput(nil) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:2: direct log.Default().SetOutput through std"},
		},
		{
			name: "dot import of log in a sibling file is still reported",
			files: map[string]string{
				"p/a_test.go": "package p\nimport . \"log\"\nfunc f() { _ = Flags() }\n",
				"p/b_test.go": "package p\nimport \"log/slog\"\nfunc f() { slog.SetDefault(nil) }\n",
			},
			checked: 2,
			want: []string{
				`p/a_test.go:2: dot import of "log"`,
				"p/b_test.go:3: direct slog.SetDefault",
			},
		},
		{
			name: "reused name is reported conservatively",
			files: map[string]string{
				"p/a.go": "package p\nimport \"log\"\nvar std = log.Default()\n",
				"p/b_test.go": "package p\ntype fake struct{}\nfunc (fake) SetOutput(any) {}\n" +
					"func g(std fake) { std.SetOutput(nil) }\n",
			},
			checked: 1,
			want:    []string{"p/b_test.go:4: direct log.Default().SetOutput through std"},
		},
		{
			name: "internal testutil holder used by its own tests is exempt",
			files: map[string]string{
				"internal/testutil/a.go":      "package testutil\nimport \"log\"\nvar std = log.Default()\n",
				"internal/testutil/a_test.go": "package testutil\nfunc f() { std.SetOutput(nil) }\n",
			},
		},
		{
			name: "build tagged holder file",
			files: map[string]string{
				"p/a_linux.go": "//go:build linux\n\npackage p\nimport \"log\"\nvar std = log.Default()\n",
				"p/a_test.go":  "package p\nfunc f() { std.SetFlags(0) }\n",
			},
			checked: 1,
			want:    []string{"p/a_test.go:2: direct log.Default().SetFlags through std"},
		},
		{
			name: "cgo file in the package",
			files: map[string]string{
				"p/c.go":      "package p\n\n// #include <stdio.h>\nimport \"C\"\n",
				"p/a_test.go": "package p\nfunc f() {}\n",
			},
			checked: 1,
		},
		{
			name: "helper file of a test package uses a sibling holder",
			files: map[string]string{
				"test/helpers/a.go": "package helpers\nimport \"log\"\nvar std = log.Default()\n",
				"test/helpers/b.go": "package helpers\nfunc swap(w any) { std.SetOutput(w) }\n",
			},
			checked: 2,
			want:    []string{"test/helpers/b.go:2: direct log.Default().SetOutput through std"},
		},
		{
			name: "findings follow directory and file order",
			files: map[string]string{
				"q/z_test.go": "package q\nimport \"log\"\nfunc f() { log.SetFlags(0) }\n",
				"p/b_test.go": "package p\nimport \"log\"\nfunc f() { log.SetFlags(0) }\n",
				"p/a_test.go": "package p\nimport \"log\"\nfunc f() { log.SetFlags(0) }\n",
			},
			checked: 3,
			want: []string{
				"p/a_test.go:3: direct log.SetFlags",
				"p/b_test.go:3: direct log.SetFlags",
				"q/z_test.go:3: direct log.SetFlags",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repository := fstest.MapFS{}
			for name, source := range tt.files {
				repository[name] = &fstest.MapFile{Data: []byte(source)}
			}
			got, checked, err := findDirectDefaultLoggerSwaps(repository)
			require.NoError(t, err)
			require.Equal(t, tt.checked, checked)
			require.Equal(t, tt.want, got)
		})
	}
}

func FuzzDetectDefaultLoggerSwapsAcrossFiles(f *testing.F) {
	for _, seed := range [][2]string{
		{"package p\nimport \"log\"\nvar std = log.Default()\n", "package p\nfunc f(w any) { std.SetOutput(w) }\n"},
		{"package p\nimport \"log\"\nvar std *log.Logger\nfunc init() { std = log.Default() }\n", "package p\nfunc f() { std.SetFlags(0) }\n"},
		{"package p\nimport \"log\"\ntype h struct{ a, b int; l *log.Logger }\nfunc (h) get() *log.Logger { return log.Default() }\n", "package p\nfunc f() { x := h{1, 2, nil}; x.get().SetFlags(0); x.l.SetOutput(nil) }\n"},
		{"package p\nimport \"log\"\ntype h struct{ *log.Logger }\nfunc pair() (int, *log.Logger) { return 0, log.Default() }\n", "package p\nfunc f() { _, l := pair(); l.SetFlags(0); x := h{l}; x.SetOutput(nil) }\n"},
		{"package p\nimport \"testing\"\nimport \"log\"\nvar std = log.Default()\n", "package p\nvar _ = std\nfunc f() { std.SetFlags(0) }\n"},
		{"", ""}, {"package p\nfunc (", "package p\n"}, {"package p\n", "package q\nfunc ("},
	} {
		f.Add([]byte(seed[0]), []byte(seed[1]))
	}
	f.Fuzz(func(t *testing.T, a, b []byte) {
		repository := fstest.MapFS{
			"p/a.go":      {Data: a},
			"p/b_test.go": {Data: b},
		}
		findings, _, err := findDirectDefaultLoggerSwaps(repository)

		lines := map[string]int{"p/a.go": bytes.Count(a, []byte{'\n'}) + 1, "p/b_test.go": bytes.Count(b, []byte{'\n'}) + 1}
		parsable := true
		importsTesting := false
		for name, source := range map[string][]byte{"p/a.go": a, "p/b_test.go": b} {
			file, parseErr := parser.ParseFile(token.NewFileSet(), name, source, parser.ImportsOnly)
			if _, fullErr := parser.ParseFile(token.NewFileSet(), name, source, 0); fullErr != nil {
				parsable = false
			}
			if parseErr == nil && name == "p/a.go" {
				for _, spec := range file.Imports {
					importPath, _ := strconv.Unquote(spec.Path.Value)
					importsTesting = importsTesting || importPath == "testing"
				}
			}
		}
		if !parsable {
			require.Error(t, err)
			require.Nil(t, findings)
			return
		}
		require.NoError(t, err)

		for _, finding := range findings {
			var name string
			var line int
			switch {
			case strings.HasPrefix(finding, "p/b_test.go:"):
				name = "p/b_test.go"
			case importsTesting && strings.HasPrefix(finding, "p/a.go:"):
				name = "p/a.go"
			default:
				t.Fatalf("finding %q names a file that is not checked", finding)
			}
			_, scanErr := fmt.Sscanf(strings.TrimPrefix(finding, name+":"), "%d:", &line)
			require.NoError(t, scanErr, "finding %q", finding)
			require.GreaterOrEqual(t, line, 1, "finding %q", finding)
			require.LessOrEqual(t, line, lines[name], "finding %q", finding)
		}
		again, _, againErr := findDirectDefaultLoggerSwaps(repository)
		require.NoError(t, againErr)
		require.Equal(t, findings, again)
	})
}

// findDirectDefaultLoggerSwaps walks the repository and checks the test files
// and the non-test files of test helper packages. Every Go file of a walked
// directory is parsed once and grouped by package clause, so the holders that a
// package declares in any of its files are known when a file is checked.
func findDirectDefaultLoggerSwaps(repository fs.FS) (findings []string, checked int, err error) {
	directories := map[string][]string{}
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
		if strings.HasSuffix(name, ".go") {
			directories[path.Dir(name)] = append(directories[path.Dir(name)], name)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	for _, directory := range slices.Sorted(maps.Keys(directories)) {
		directoryFindings, directoryChecked, checkErr := checkDirectory(repository, directories[directory])
		if checkErr != nil {
			return findings, checked, checkErr
		}
		findings = append(findings, directoryFindings...)
		checked += directoryChecked
	}
	return findings, checked, nil
}

// checkDirectory parses the Go files of one directory, in the order given, and
// checks the test files and the helper files against the holders of their own
// package. The files of internal/testutil contribute holders but are never
// reported. Findings follow the order of the files.
func checkDirectory(repository fs.FS, names []string) (findings []string, checked int, err error) {
	fset := token.NewFileSet()
	files := make([]packageFile, len(names))
	packages := make([]string, len(names))
	check := make([]bool, len(names))
	byPackage := map[string][]packageFile{}
	for i, name := range names {
		data, readErr := fs.ReadFile(repository, name)
		if readErr != nil {
			return nil, 0, readErr
		}
		file, parseErr := parser.ParseFile(fset, name, data, 0)
		if parseErr != nil {
			return nil, 0, parseErr
		}
		parsed, importErr := newPackageFile(name, file)
		if importErr != nil {
			return nil, 0, importErr
		}
		checkFile := path.Dir(name) != "internal/testutil"
		if checkFile && !strings.HasSuffix(name, "_test.go") {
			if checkFile, err = isTestHelperFile(name, file); err != nil {
				return nil, 0, err
			}
		}
		files[i], packages[i], check[i] = parsed, file.Name.Name, checkFile
		byPackage[packages[i]] = append(byPackage[packages[i]], parsed)
	}

	facts := map[string]*loggerFacts{}
	for i, file := range files {
		if !check[i] {
			continue
		}
		checked++
		if facts[packages[i]] == nil {
			computed := packageLoggerFacts(byPackage[packages[i]])
			facts[packages[i]] = &computed
		}
		findings = append(findings, detectPackageDefaultLoggerSwaps(fset, file, facts[packages[i]])...)
	}
	return findings, checked, nil
}

// isTestHelperFile reports whether a non-test Go file belongs to a package that
// only tests compile: a file below a subpackage of internal/testutil or below
// test/, or any file that imports "testing".
func isTestHelperFile(name string, file *ast.File) (bool, error) {
	if strings.HasPrefix(name, "internal/testutil/") || strings.HasPrefix(name, "test/") {
		return true, nil
	}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return false, err
		}
		if importPath == "testing" {
			return true, nil
		}
	}
	return false, nil
}

// detectDirectDefaultLoggerSwaps checks one file as a package of its own.
func detectDirectDefaultLoggerSwaps(filename string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	parsed, err := newPackageFile(filename, file)
	if err != nil {
		return nil, err
	}
	facts := packageLoggerFacts([]packageFile{parsed})
	return detectPackageDefaultLoggerSwaps(fset, parsed, &facts), nil
}

// detectPackageDefaultLoggerSwaps reports the swaps of the default logger in
// one file, given the holders that its package declares.
func detectPackageDefaultLoggerSwaps(fset *token.FileSet, file packageFile, facts *loggerFacts) []string {
	var findings []string
	for _, spec := range file.dotImports {
		findings = append(findings, fmt.Sprintf("%s:%d: dot import of %q", file.name, fset.Position(spec.pos).Line, spec.path))
	}
	if len(file.logNames) == 0 && len(file.slogNames) == 0 && facts.empty() {
		return findings
	}

	for _, decl := range file.file.Decls {
		holder := loggerHolder{logNames: file.logNames, facts: facts}
		if len(file.logNames) > 0 || !facts.empty() {
			holder.aliases = localAliases(decl, file.logNames, facts)
		}
		ast.Inspect(decl, func(node ast.Node) bool {
			sel, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			line := fset.Position(sel.Sel.Pos()).Line
			target := unwrapParens(sel.X)
			swap := sel.Sel.Name == "SetOutput" || sel.Sel.Name == "SetFlags"
			if ident, ok := target.(*ast.Ident); ok {
				if file.slogNames[ident.Name] && sel.Sel.Name == "SetDefault" {
					findings = append(findings, fmt.Sprintf("%s:%d: direct slog.SetDefault", file.name, line))
					return true
				}
				if file.logNames[ident.Name] && swap {
					findings = append(findings, fmt.Sprintf("%s:%d: direct log.%s", file.name, line, sel.Sel.Name))
					return true
				}
			}
			switch {
			case !swap:
			case isLogDefaultCall(target, file.logNames):
				findings = append(findings, fmt.Sprintf("%s:%d: direct log.Default().%s", file.name, line, sel.Sel.Name))
			case holder.holds(target):
				findings = append(findings, fmt.Sprintf("%s:%d: direct log.Default().%s through %s", file.name, line, sel.Sel.Name, types.ExprString(target)))
			}
			return true
		})
	}
	return findings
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
