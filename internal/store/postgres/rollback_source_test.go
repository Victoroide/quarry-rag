package postgres

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const pgxImportPath = "github.com/jackc/pgx/v5"

// uncheckedRollbacks scans files for transactions that roll back on an
// unbounded or caller-canceled context, call Rollback as a method value, as a
// method expression or without a context, or delegate rollback to pgx.BeginFunc
// or pgx.BeginTxFunc.
func uncheckedRollbacks(fset *token.FileSet, files []*ast.File) (violations []string, checked int) {
	info := resolveIdentifiers(fset, files)
	facts := collectContextFacts(files, info)
	for _, file := range files {
		pgxPkg := importName(file, pgxImportPath)

		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			stack = append(stack, n)

			switch node := n.(type) {
			case *ast.SelectorExpr:
				if pgxPkg != "" && pgxPkg != "_" && pgxPkg != "." {
					if x, ok := node.X.(*ast.Ident); ok && x.Name == pgxPkg &&
						(node.Sel.Name == "BeginFunc" || node.Sel.Name == "BeginTxFunc") {
						violations = append(violations, fmt.Sprintf("%s: %s.%s rolls back with the caller's context; use withBoundedTx",
							fset.Position(node.Pos()), pgxPkg, node.Sel.Name))
					}
				}
				if node.Sel.Name == "Rollback" {
					if call, ok := stack[len(stack)-2].(*ast.CallExpr); !ok || call.Fun != node {
						if !isMethodExprCallTarget(stack, node) {
							violations = append(violations, fmt.Sprintf("%s: Rollback is used as a method value; call it with a bounded context",
								fset.Position(node.Pos())))
						}
					}
				}
			case *ast.Ident:
				if pgxPkg == "." && (node.Name == "BeginFunc" || node.Name == "BeginTxFunc") {
					violations = append(violations, fmt.Sprintf("%s: %s rolls back with the caller's context; use withBoundedTx",
						fset.Position(node.Pos()), node.Name))
				}
			case *ast.CallExpr:
				sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Rollback" {
					return true
				}
				if len(node.Args) != 1 {
					checked++
					form := "called as a method expression"
					if len(node.Args) == 0 {
						form = "called without a context"
					}
					violations = append(violations, fmt.Sprintf("%s: Rollback is %s; call tx.Rollback with a bounded context",
						fset.Position(node.Pos()), form))
					return true
				}
				if node.Fun != sel {
					return true
				}
				checked++
				if problem := facts.rollbackProblem(node, stack, info); problem != "" {
					violations = append(violations, fmt.Sprintf("%s: %s", fset.Position(node.Pos()), problem))
				}
			}
			return true
		})
	}
	return violations, checked
}

// isMethodExprCallTarget reports whether sel is the parenthesized callee of an
// enclosing CallExpr already reported for its argument count.
func isMethodExprCallTarget(stack []ast.Node, sel *ast.SelectorExpr) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		if _, ok := stack[i].(*ast.ParenExpr); ok {
			continue
		}
		call, ok := stack[i].(*ast.CallExpr)
		return ok && ast.Unparen(call.Fun) == sel && len(call.Args) != 1
	}
	return false
}

// ctxBinding is one place that sets a context variable.
type ctxBinding struct {
	bounded bool
	pos     token.Pos
	fn      ast.Node     // innermost function holding the binding
	cancel  types.Object // the cancel returned with a bounded context, if named
}

// cancelUse is one reference to a cancel function.
type cancelUse struct {
	deferred bool // the operand of a defer statement, as defer cancel()
	stmt     bool // a call statement, as cancel()
	pos      token.Pos
	fn       ast.Node
	loops    []ast.Node
}

type contextFacts struct {
	bindings map[types.Object][]ctxBinding
	address  map[types.Object]bool
	uses     map[types.Object][]cancelUse
	// deferredLits maps a function literal called by a defer statement to that statement.
	deferredLits map[*ast.FuncLit]*ast.DeferStmt
	// calledLits holds function literals that are called where they are written.
	calledLits map[*ast.FuncLit]bool
	// gotoLoops maps each function to the spans of its backward goto loops.
	gotoLoops map[ast.Node][]gotoLoop
	// rebinds marks cancel identifier nodes on the left-hand side of a bounded
	// context assignment so they are not recorded as cancel uses.
	rebinds map[*ast.Ident]bool
}

// collectContextFacts records context bindings, address-taking, cancel uses,
// and backward goto loops across files. The cancel slot of a bounded rebinding
// is not recorded as a cancel use.
func collectContextFacts(files []*ast.File, info *types.Info) *contextFacts {
	facts := &contextFacts{
		bindings:     map[types.Object][]ctxBinding{},
		address:      map[types.Object]bool{},
		uses:         map[types.Object][]cancelUse{},
		deferredLits: map[*ast.FuncLit]*ast.DeferStmt{},
		calledLits:   map[*ast.FuncLit]bool{},
		gotoLoops:    backwardGotoLoops(files),
		rebinds:      map[*ast.Ident]bool{},
	}
	for _, file := range files {
		ctxPkg := importName(file, "context")
		bounded := func(expr ast.Expr) bool {
			return ctxPkg != "" && ctxPkg != "_" && isBoundedRollbackCtxExpr(expr, ctxPkg)
		}
		var stack []ast.Node
		bind := func(id *ast.Ident, b ctxBinding) {
			if obj := identObject(info, id); obj != nil {
				b.pos = id.Pos()
				b.fn = enclosingFunc(stack)
				facts.bindings[obj] = append(facts.bindings[obj], b)
			}
		}
		bindFields := func(list *ast.FieldList) {
			if list == nil {
				return
			}
			for _, field := range list.List {
				for _, id := range field.Names {
					bind(id, ctxBinding{})
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			stack = append(stack, n)
			switch node := n.(type) {
			case *ast.FuncDecl:
				bindFields(node.Recv)
				bindFields(node.Type.Params)
				bindFields(node.Type.Results)
			case *ast.FuncLit:
				bindFields(node.Type.Params)
				bindFields(node.Type.Results)
			case *ast.DeferStmt:
				if lit, ok := node.Call.Fun.(*ast.FuncLit); ok {
					facts.deferredLits[lit] = node
				}
			case *ast.CallExpr:
				if lit, ok := node.Fun.(*ast.FuncLit); ok {
					if _, deferred := stack[len(stack)-2].(*ast.DeferStmt); !deferred {
						if _, async := stack[len(stack)-2].(*ast.GoStmt); !async {
							facts.calledLits[lit] = true
						}
					}
				}
			case *ast.AssignStmt:
				for idx, lhs := range node.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					b := ctxBinding{bounded: idx == 0 && len(node.Rhs) == 1 &&
						(node.Tok == token.DEFINE || node.Tok == token.ASSIGN) && bounded(node.Rhs[0])}
					if b.bounded && len(node.Lhs) == 2 {
						if cancel, ok := node.Lhs[1].(*ast.Ident); ok && cancel.Name != "_" {
							b.cancel = identObject(info, cancel)
							if b.cancel != nil {
								facts.rebinds[cancel] = true
							}
						}
					}
					bind(id, b)
				}
			case *ast.ValueSpec:
				for idx, id := range node.Names {
					if id.Name == "_" {
						continue
					}
					b := ctxBinding{bounded: idx == 0 && len(node.Values) == 1 && bounded(node.Values[0])}
					if b.bounded && len(node.Names) == 2 && node.Names[1].Name != "_" {
						b.cancel = identObject(info, node.Names[1])
					}
					bind(id, b)
				}
			case *ast.RangeStmt:
				for _, expr := range []ast.Expr{node.Key, node.Value} {
					if id, ok := expr.(*ast.Ident); ok && id.Name != "_" {
						bind(id, ctxBinding{})
					}
				}
			case *ast.UnaryExpr:
				if id, ok := node.X.(*ast.Ident); ok && node.Op == token.AND {
					if obj := identObject(info, id); obj != nil {
						facts.address[obj] = true
					}
				}
			case *ast.Ident:
				if facts.rebinds[node] {
					return true
				}
				obj := info.Uses[node]
				if obj == nil {
					return true
				}
				use := cancelUse{pos: node.Pos(), fn: enclosingFunc(stack), loops: enclosingLoops(stack)}
				if len(stack) >= 3 {
					if call, ok := stack[len(stack)-2].(*ast.CallExpr); ok && call.Fun == node && len(call.Args) == 0 {
						switch stack[len(stack)-3].(type) {
						case *ast.DeferStmt:
							use.deferred = true
						case *ast.ExprStmt:
							use.stmt = true
						}
					}
				}
				facts.uses[obj] = append(facts.uses[obj], use)
			}
			return true
		})
	}
	return facts
}

// rollbackProblem explains why call, a Rollback with one argument, may run
// on an unbounded or canceled context, or returns "".
func (f *contextFacts) rollbackProblem(call *ast.CallExpr, stack []ast.Node, info *types.Info) string {
	const unbound = "Rollback argument is not bound to context.WithTimeout(context.WithoutCancel(...), ...)"
	arg, ok := call.Args[0].(*ast.Ident)
	if !ok || arg.Name == "_" {
		return unbound
	}
	obj, ok := info.Uses[arg].(*types.Var)
	if !ok || len(f.bindings[obj]) == 0 {
		return unbound
	}
	if f.address[obj] {
		return "Rollback argument has its address taken"
	}
	for _, b := range f.bindings[obj] {
		if !b.bounded {
			return unbound
		}
	}
	for _, b := range f.bindings[obj] {
		if b.cancel == nil {
			continue
		}
		if problem := f.cancelProblem(b, call, stack); problem != "" {
			return problem
		}
	}
	return ""
}

// cancelProblem reports a use of the binding's cancel that can run before the
// Rollback call. A backward goto forms a loop like for and range.
func (f *contextFacts) cancelProblem(b ctxBinding, call *ast.CallExpr, stack []ast.Node) string {
	const early = "the cancel of the Rollback context can run before Rollback"
	// Find where the Rollback runs relative to the binding's function: inline,
	// inside literals called in place, or inside a literal deferred there.
	var deferredAt token.Pos
	switch parent := stack[len(stack)-2].(type) {
	case *ast.GoStmt:
		return early
	case *ast.DeferStmt:
		// A deferred Rollback runs when its own function returns.
		if enclosingFunc(stack) == b.fn {
			deferredAt = parent.Pos()
		}
	}
	for i := len(stack) - 1; i >= 0 && stack[i] != b.fn; i-- {
		lit, ok := stack[i].(*ast.FuncLit)
		if !ok {
			continue
		}
		if stmt, deferred := f.deferredLits[lit]; deferred && enclosingFunc(stack[:i]) == b.fn {
			deferredAt = stmt.Pos()
			continue
		}
		if !f.calledLits[lit] {
			return early
		}
	}
	callLoops := enclosingLoops(stack)
	for _, use := range f.uses[b.cancel] {
		switch {
		case use.fn != b.fn:
			return early
		case use.deferred:
			if deferredAt.IsValid() && deferredAt < use.pos {
				return early
			}
		case use.stmt && use.pos > call.End() && !deferredAt.IsValid():
			for _, loop := range use.loops {
				if slices.Contains(callLoops, loop) && (b.pos < loop.Pos() || b.pos >= loop.End()) {
					return early
				}
			}
			for _, loop := range f.gotoLoops[b.fn] {
				if loop.start <= call.Pos() && call.End() <= loop.end &&
					loop.start <= use.pos && use.pos < loop.end &&
					(b.pos < loop.start || b.pos >= loop.end) {
					return early
				}
			}
		default:
			return early
		}
	}
	return ""
}

func isBoundedRollbackCtxExpr(expr ast.Expr, ctxPkg string) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 || !isPkgFuncCall(call.Fun, ctxPkg, "WithTimeout") {
		return false
	}
	inner, ok := call.Args[0].(*ast.CallExpr)
	if !ok || len(inner.Args) != 1 || !isPkgFuncCall(inner.Fun, ctxPkg, "WithoutCancel") {
		return false
	}
	return true
}

func isPkgFuncCall(fun ast.Expr, pkgName, funcName string) bool {
	if pkgName == "." {
		id, ok := fun.(*ast.Ident)
		return ok && id.Name == funcName
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != funcName {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkgName
}

func TestPostgresRollbacksAreBounded(t *testing.T) {
	fset, files := parsePackageSources(t)
	violations, checked := uncheckedRollbacks(fset, files)
	require.Positive(t, checked, "expected at least one Rollback call in internal/store/postgres")
	require.Empty(t, violations, "roll back with rollbackFencedWriterTx, rollbackIngestTx or a context from context.WithTimeout(context.WithoutCancel(ctx), d)")
}

// rollbackSource wraps declarations in a file that imports context, time and
// pgx.
func rollbackSource(decls string) string {
	return "package p\nimport (\n\t\"context\"\n\t\"time\"\n\t\"github.com/jackc/pgx/v5\"\n)\n" + decls
}

func TestRollbackSourceCheck(t *testing.T) {
	cases := []struct {
		name string
		src  string
		// srcs holds one source per file when a case spans several files.
		srcs           []string
		wantViolations int
		wantChecked    int
		wantMessages   []string
	}{
		{
			name: "caller context",
			src: `package p
import (
	"context"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	_ = tx.Rollback(ctx)
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "WithoutCancel only",
			src: `package p
import (
	"context"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	_ = tx.Rollback(context.WithoutCancel(ctx))
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "WithoutCancel variable only",
			src: `package p
import (
	"context"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	c := context.WithoutCancel(ctx)
	_ = tx.Rollback(c)
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "Background",
			src: `package p
import (
	"context"
	"github.com/jackc/pgx/v5"
)
func f(tx pgx.Tx) {
	_ = tx.Rollback(context.Background())
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "unbounded variable",
			src: `package p
import (
	"context"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	var c context.Context
	_ = tx.Rollback(c)
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "WithTimeout without WithoutCancel",
			src: `package p
import (
	"context"
	"time"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = tx.Rollback(c)
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "closure over variable later reassigned",
			src: `package p
import (
	"context"
	"time"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	defer func() { _ = tx.Rollback(c) }()
	c = ctx
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "parameter shadowing bounded variable",
			src: `package p
import (
	"context"
	"time"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	func(c context.Context) {
		_ = tx.Rollback(c)
	}(ctx)
}`,
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "aliased pgxv5.BeginTxFunc",
			src: `package p
import (
	"context"
	pgxv5 "github.com/jackc/pgx/v5"
)
func f(ctx context.Context, db *pgxv5.Conn) error {
	return pgxv5.BeginTxFunc(ctx, db, pgxv5.TxOptions{}, func(pgxv5.Tx) error { return nil })
}`,
			wantViolations: 1,
			wantChecked:    0,
		},
		{
			name: "pgx.BeginFunc",
			src: `package p
import (
	"context"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, db *pgx.Conn) error {
	return pgx.BeginFunc(ctx, db, func(pgx.Tx) error { return nil })
}`,
			wantViolations: 1,
			wantChecked:    0,
		},
		{
			name: "helper function",
			src: `package p
import (
	"context"
	"time"
	"github.com/jackc/pgx/v5"
)
func rollbackHelper(ctx context.Context, tx pgx.Tx) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(cleanupCtx)
}`,
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "sync.OnceFunc closure defining its own bounded context",
			src: `package p
import (
	"context"
	"sync"
	"time"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) func() {
	return sync.OnceFunc(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanupCtx)
	})
}`,
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "deferred func with its own bounded context",
			src: `package p
import (
	"context"
	"time"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(rbCtx)
	}()
}`,
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "if err := tx.Rollback(c)",
			src: `package p
import (
	"context"
	"errors"
	"time"
	"github.com/jackc/pgx/v5"
)
func f(ctx context.Context, tx pgx.Tx) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(cleanupCtx); err == nil || errors.Is(err, pgx.ErrTxClosed) {
		return
	}
}`,
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "method value assigned and called",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	rollback := tx.Rollback
	_ = rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    0,
		},
		{
			name: "method value passed to a helper",
			src: rollbackSource(`func run(func(context.Context) error) {}
func f(ctx context.Context, tx pgx.Tx) {
	run(tx.Rollback)
}`),
			wantViolations: 1,
			wantChecked:    0,
		},
		{
			name: "parenthesized method value call",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = (tx.Rollback)(c)
}`),
			wantViolations: 1,
			wantChecked:    0,
		},
		{
			name: "reassignment in a nested literal",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	func() { c = ctx }()
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "write through a pointer",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	p := &c
	*p = ctx
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "package variable hidden by an unrelated inner block",
			src: rollbackSource(`var c = context.Background()
func f(ctx context.Context, tx pgx.Tx, ok bool) {
	if ok {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = c
	}
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "local variable hidden by an inner block",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, ok bool) {
	c := ctx
	if ok {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = c
	}
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "package variable reassigned in another file",
			srcs: []string{
				rollbackSource(`var c, stop = context.WithTimeout(context.WithoutCancel(context.Background()), time.Second)
func f(tx pgx.Tx) {
	_ = tx.Rollback(c)
	_ = stop
}`),
				rollbackSource(`func g() {
	c = context.Background()
}`),
			},
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "cancel before Rollback",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	cancel()
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "cancel in an earlier block",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, ok bool) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	if ok {
		cancel()
	}
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "cancel after Rollback",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	_ = tx.Rollback(c)
	cancel()
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "cancel inside a loop that holds Rollback only",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, xs []int) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	for range xs {
		_ = tx.Rollback(c)
		cancel()
	}
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "context created inside the loop",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, xs []int) {
	for range xs {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = tx.Rollback(c)
		cancel()
	}
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "deferred Rollback registered before defer cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer func() { _ = tx.Rollback(c) }()
	defer cancel()
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "deferred Rollback registered after defer cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	defer func() { _ = tx.Rollback(c) }()
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "Rollback in a goroutine",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	go func() { _ = tx.Rollback(c) }()
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "cancel stored in a variable",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	stop := cancel
	defer stop()
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "cancel inside a literal called before Rollback",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	func() { cancel() }()
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "blank cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, _ := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	_ = tx.Rollback(c)
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "var declaration with defer cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	var c, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(c)
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "Rollback in a literal called in place",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	func() { _ = tx.Rollback(c) }()
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "range variable",
			src: rollbackSource(`func f(cs []context.Context, tx pgx.Tx) {
	for _, c := range cs {
		_ = tx.Rollback(c)
	}
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "deferred Rollback call registered before defer cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer tx.Rollback(c)
	defer cancel()
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "deferred Rollback call registered after defer cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	defer tx.Rollback(c)
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "Rollback call started as a goroutine",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	go tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "backward goto re-runs Rollback after cancel",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, ok bool) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
L:
	_ = tx.Rollback(c)
	cancel()
	if ok {
		goto L
	}
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "backward goto with the binding inside the region",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, ok bool) {
L:
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	_ = tx.Rollback(c)
	cancel()
	if ok {
		goto L
	}
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "forward goto",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(c)
	goto L
L:
	cancel()
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "backward goto that does not hold Rollback",
			src: rollbackSource(`func work() {}
func f(ctx context.Context, tx pgx.Tx, ok bool) {
L:
	work()
	if ok {
		goto L
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	_ = tx.Rollback(c)
	cancel()
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "goto inside a function literal does not form a loop for the outer function",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx, ok bool) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	if false {
		goto L
	}
L:
	_ = tx.Rollback(c)
	cancel()
	func() {
	L:
		if ok {
			goto L
		}
	}()
}`),
			wantViolations: 0,
			wantChecked:    1,
		},
		{
			name: "zero-argument call",
			src: `package p
type T struct{}
func (T) Rollback() error { return nil }
func f(t T) {
	_ = t.Rollback()
}`,
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"Rollback is called without a context"},
		},
		{
			name: "database/sql rollback",
			src: `package p
import "database/sql"
func f(tx *sql.Tx) {
	_ = tx.Rollback()
}`,
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"Rollback is called without a context"},
		},
		{
			name: "parenthesized zero-argument call",
			src: `package p
type T struct{}
func (T) Rollback() error { return nil }
func f(t T) {
	_ = (t.Rollback)()
}`,
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"Rollback is called without a context"},
		},
		{
			name: "method expression with a bounded context",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = pgx.Tx.Rollback(tx, c)
}`),
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"called as a method expression"},
		},
		{
			name: "method expression with the caller context",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	_ = pgx.Tx.Rollback(tx, ctx)
}`),
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"called as a method expression"},
		},
		{
			name: "parenthesized method expression",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	_ = (pgx.Tx.Rollback)(tx, ctx)
}`),
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"called as a method expression"},
		},
		{
			name: "method expression of a local type",
			src: rollbackSource(`type T struct{}
func (T) Rollback(context.Context) error { return nil }
func f(ctx context.Context) {
	_ = T.Rollback(T{}, ctx)
}`),
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"called as a method expression"},
		},
		{
			name: "pointer method expression",
			src: rollbackSource(`type T struct{}
func (*T) Rollback(context.Context) error { return nil }
func f(ctx context.Context) {
	_ = (*T).Rollback(&T{}, ctx)
}`),
			wantViolations: 1,
			wantChecked:    1,
			wantMessages:   []string{"called as a method expression"},
		},
		{
			name: "method expression stored, not called",
			src: rollbackSource(`func f() {
	fn := pgx.Tx.Rollback
	_ = fn
}`),
			wantViolations: 1,
			wantChecked:    0,
			wantMessages:   []string{"used as a method value"},
		},
		{
			name: "reassigned cancel with its own defers",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(c)
	c, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(c)
}`),
			wantViolations: 0,
			wantChecked:    2,
		},
		{
			name: "reassigned cancel called early",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	c, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	cancel()
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
		{
			name: "reassignment of cancel to another value",
			src: rollbackSource(`func f(ctx context.Context, tx pgx.Tx) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	cancel = func() {}
	_ = tx.Rollback(c)
}`),
			wantViolations: 1,
			wantChecked:    1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sources := tc.srcs
			if len(sources) == 0 {
				sources = []string{tc.src}
			}
			fset := token.NewFileSet()
			var files []*ast.File
			for i, src := range sources {
				file, err := parser.ParseFile(fset, fmt.Sprintf("case_%c.go", 'a'+i), src, 0)
				require.NoError(t, err)
				files = append(files, file)
			}

			violations, checked := uncheckedRollbacks(fset, files)
			require.Len(t, violations, tc.wantViolations, "violations: %v", violations)
			require.Equal(t, tc.wantChecked, checked)
			if len(tc.wantMessages) > 0 {
				require.Len(t, violations, len(tc.wantMessages))
				for i, message := range tc.wantMessages {
					require.True(t, strings.Contains(violations[i], message), "violation %d: %s", i, violations[i])
				}
			}
		})
	}
}
