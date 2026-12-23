package unit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// shutdownStep is one wait of the shutdown that the server code bounds.
type shutdownStep struct {
	name     string
	duration time.Duration
}

func (s shutdownStep) String() string { return fmt.Sprintf("%s %v", s.name, s.duration) }

// longestShutdown returns the time from the termination signal to the end of
// the process in the worst case, with the default drain delay. It reads the
// waits from the server code, so a change of one of them changes the result.
func longestShutdown(t *testing.T) (time.Duration, []shutdownStep) {
	t.Helper()
	fset := token.NewFileSet()
	parse := func(path string) *ast.File {
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		return file
	}
	configFile := parse("../../internal/config/config.go")
	workerFile := parse("../../internal/worker/worker.go")
	mainFile := parse("../../cmd/server/main.go")

	var steps []shutdownStep
	add := func(name string, d time.Duration) {
		steps = append(steps, shutdownStep{name: name, duration: d})
	}

	// The drain delay is the default of the SHUTDOWN_DRAIN_DELAY setting.
	var drain time.Duration
	var drainFound bool
	ast.Inspect(configFile, func(n ast.Node) bool {
		row, ok := n.(*ast.CompositeLit)
		if !ok || len(row.Elts) != 3 {
			return true
		}
		name, ok := row.Elts[0].(*ast.BasicLit)
		if !ok || name.Kind != token.STRING || name.Value != strconv.Quote("SHUTDOWN_DRAIN_DELAY") {
			return true
		}
		drain, drainFound = evalDuration(t, row.Elts[2], nil), true
		return false
	})
	require.True(t, drainFound, "the default of SHUTDOWN_DRAIN_DELAY is not in internal/config/config.go")
	add("drain delay", drain)

	// After the bound the worker and the sweeper still release their leases, within stateTimeout.
	workerConsts := durationConstants(t, workerFile)
	release, ok := workerConsts["stateTimeout"]
	require.True(t, ok, "stateTimeout is not a constant of internal/worker/worker.go")

	var serveFound bool
	var deferred []shutdownStep
	for _, decl := range mainFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		switch fn.Name.Name {
		case "serve":
			serveFound = true
			timeouts := withTimeouts(t, fn.Body)
			require.Len(t, timeouts, 1, "serve has one bound for the stop of the listeners")
			add("HTTP requests", timeouts[0])
		case "runServer":
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				stmt, ok := n.(*ast.DeferStmt)
				if !ok {
					return true
				}
				literal, ok := stmt.Call.Fun.(*ast.FuncLit)
				if !ok {
					return true
				}
				for _, d := range withTimeouts(t, literal.Body) {
					deferred = append(deferred, shutdownStep{name: deferredStepName(literal), duration: d})
				}
				return false
			})
		}
	}
	require.True(t, serveFound, "cmd/server/main.go has no function serve")
	names := map[string]bool{}
	for _, step := range deferred {
		names[step.name] = true
		if step.name == "worker" || step.name == "vector sweeper" {
			step.duration += release
			step.name += " and lease release"
		}
		steps = append(steps, step)
	}
	require.True(t, names["worker"] && names["vector sweeper"] && names["trace export"],
		"runServer no longer defers the worker, the sweeper and the trace export with a bound: %v", deferred)

	var total time.Duration
	for _, step := range steps {
		total += step.duration
	}
	return total, steps
}

// deferredStepName names a deferred function by the shutdown call it makes.
func deferredStepName(literal *ast.FuncLit) string {
	name := "unknown"
	ast.Inspect(literal.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if fun.Sel.Name == "ShutdownContext" {
				switch recv := fun.X.(*ast.Ident); recv.Name {
				case "w":
					name = "worker"
				case "sweeper":
					name = "vector sweeper"
				}
			}
		case *ast.Ident:
			if fun.Name == "shutdownTracing" {
				name = "trace export"
			}
		}
		return true
	})
	return name
}

// withTimeouts returns the bound of every context.WithTimeout in a block.
func withTimeouts(t *testing.T, block *ast.BlockStmt) []time.Duration {
	t.Helper()
	var found []time.Duration
	ast.Inspect(block, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "WithTimeout" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "context" {
			return true
		}
		found = append(found, evalDuration(t, call.Args[1], nil))
		return true
	})
	return found
}

func durationConstants(t *testing.T, file *ast.File) map[string]time.Duration {
	t.Helper()
	consts := map[string]time.Duration{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if i < len(value.Values) {
					if d, ok := tryDuration(value.Values[i], consts); ok {
						consts[name.Name] = d
					}
				}
			}
		}
	}
	return consts
}

func evalDuration(t *testing.T, expr ast.Expr, consts map[string]time.Duration) time.Duration {
	t.Helper()
	d, ok := tryDuration(expr, consts)
	require.True(t, ok, "not a plain duration expression: %T", expr)
	return d
}

// tryDuration reads "<count> * time.Second" style expressions and named constants of them.
func tryDuration(expr ast.Expr, consts map[string]time.Duration) (time.Duration, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return tryDuration(e.X, consts)
	case *ast.Ident:
		d, ok := consts[e.Name]
		return d, ok
	case *ast.SelectorExpr:
		if pkg, ok := e.X.(*ast.Ident); ok && pkg.Name == "time" {
			units := map[string]time.Duration{"Nanosecond": time.Nanosecond, "Microsecond": time.Microsecond,
				"Millisecond": time.Millisecond, "Second": time.Second, "Minute": time.Minute, "Hour": time.Hour}
			d, ok := units[e.Sel.Name]
			return d, ok
		}
	case *ast.BasicLit:
		if e.Kind == token.INT {
			n, err := strconv.ParseInt(e.Value, 0, 64)
			return time.Duration(n), err == nil
		}
	case *ast.BinaryExpr:
		if e.Op != token.MUL {
			return 0, false
		}
		left, lok := tryDuration(e.X, consts)
		right, rok := tryDuration(e.Y, consts)
		return left * right, lok && rok
	}
	return 0, false
}

// stopRoom is the time beyond the longest shutdown that a Compose file must
// give, so that a step which runs a little over its bound is not killed.
const stopRoom = 10 * time.Second

// A Compose file that gives the service less time than the shutdown can take
// makes Docker kill the process in the middle of a job or a request. The
// deployment guide has to give the same times.
func TestComposeFilesAllowTheLongestShutdown(t *testing.T) {
	longest, steps := longestShutdown(t)
	require.Greater(t, longest, time.Duration(0))
	guide, err := os.ReadFile("../../docs/deployment.md")
	require.NoError(t, err)
	require.Contains(t, string(guide), fmt.Sprintf("`SHUTDOWN_DRAIN_DELAY + %.0fs`", (longest-steps[0].duration).Seconds()))
	require.Contains(t, string(guide), fmt.Sprintf("--stop-timeout %.0f \\\n", (longest+stopRoom).Seconds()))
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	for _, path := range []string{"docker-compose.yml", "docker-compose.local.yml"} {
		t.Run(path, func(t *testing.T) {
			data, err := root.ReadFile(path)
			require.NoError(t, err)
			var file struct {
				Services map[string]struct {
					StopGracePeriod string `yaml:"stop_grace_period"`
				} `yaml:"services"`
			}
			require.NoError(t, yaml.Unmarshal(data, &file))
			app, ok := file.Services["app"]
			require.True(t, ok, "%s has no service app", path)
			require.NotEmpty(t, app.StopGracePeriod,
				"%s sets no stop_grace_period, so Docker kills the service after ten seconds; the shutdown can take %v (%v)", path, longest, steps)
			period, err := time.ParseDuration(app.StopGracePeriod)
			require.NoError(t, err)
			require.GreaterOrEqual(t, period, longest+stopRoom,
				fmt.Sprintf("%s gives %v and the shutdown can take %v plus %v of room (%v)", path, period, longest, stopRoom, steps))
		})
	}
}
