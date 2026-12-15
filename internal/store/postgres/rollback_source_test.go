package postgres

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/stretchr/testify/require"
)

const pgxImportPath = "github.com/jackc/pgx/v5"

// uncheckedRollbacks scans files for transactions that roll back on an
// unbounded or caller-canceled context, or delegate rollback to pgx.BeginFunc
// or pgx.BeginTxFunc.
func uncheckedRollbacks(fset *token.FileSet, files []*ast.File) (violations []string, checked int) {
	info := resolveIdentifiers(fset, files)
	facts := collectContextFacts(files, info)
	for _, file := range files {
		pgxPkg := importName(file, pgxImportPath)

		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectorExpr:
				if pgxPkg != "" && pgxPkg != "_" && pgxPkg != "." {
					if x, ok := node.X.(*ast.Ident); ok && x.Name == pgxPkg &&
						(node.Sel.Name == "BeginFunc" || node.Sel.Name == "BeginTxFunc") {
						violations = append(violations, fmt.Sprintf("%s: %s.%s rolls back with the caller's context; use withBoundedTx",
							fset.Position(node.Pos()), pgxPkg, node.Sel.Name))
					}
				}
			case *ast.Ident:
				if pgxPkg == "." && (node.Name == "BeginFunc" || node.Name == "BeginTxFunc") {
					violations = append(violations, fmt.Sprintf("%s: %s rolls back with the caller's context; use withBoundedTx",
						fset.Position(node.Pos()), node.Name))
				}
			case *ast.CallExpr:
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Rollback" || len(node.Args) != 1 {
					return true
				}
				checked++
				if problem := facts.rollbackProblem(node, info); problem != "" {
					violations = append(violations, fmt.Sprintf("%s: %s", fset.Position(node.Pos()), problem))
				}
			}
			return true
		})
	}
	return violations, checked
}

// ctxBinding is one place that sets a context variable.
type ctxBinding struct {
	bounded bool
}

type contextFacts struct {
	bindings map[types.Object][]ctxBinding
	address  map[types.Object]bool
}

func collectContextFacts(files []*ast.File, info *types.Info) *contextFacts {
	facts := &contextFacts{
		bindings: map[types.Object][]ctxBinding{},
		address:  map[types.Object]bool{},
	}
	for _, file := range files {
		ctxPkg := importName(file, "context")
		bounded := func(expr ast.Expr) bool {
			return ctxPkg != "" && ctxPkg != "_" && isBoundedRollbackCtxExpr(expr, ctxPkg)
		}
		bind := func(id *ast.Ident, b ctxBinding) {
			if obj := identObject(info, id); obj != nil {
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
			switch node := n.(type) {
			case *ast.FuncDecl:
				bindFields(node.Recv)
				bindFields(node.Type.Params)
				bindFields(node.Type.Results)
			case *ast.FuncLit:
				bindFields(node.Type.Params)
				bindFields(node.Type.Results)
			case *ast.AssignStmt:
				for idx, lhs := range node.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					bind(id, ctxBinding{bounded: idx == 0 && len(node.Rhs) == 1 &&
						(node.Tok == token.DEFINE || node.Tok == token.ASSIGN) && bounded(node.Rhs[0])})
				}
			case *ast.ValueSpec:
				for idx, id := range node.Names {
					if id.Name == "_" {
						continue
					}
					bind(id, ctxBinding{bounded: idx == 0 && len(node.Values) == 1 && bounded(node.Values[0])})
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
			}
			return true
		})
	}
	return facts
}

// rollbackProblem explains why call, a Rollback with one argument, may run
// on an unbounded context, or returns "".
func (f *contextFacts) rollbackProblem(call *ast.CallExpr, info *types.Info) string {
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
			name: "range variable",
			src: rollbackSource(`func f(cs []context.Context, tx pgx.Tx) {
	for _, c := range cs {
		_ = tx.Rollback(c)
	}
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
		})
	}
}
