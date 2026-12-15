package postgres

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

const pgxImportPath = "github.com/jackc/pgx/v5"

// uncheckedRollbacks scans files for transactions that roll back on an
// unbounded or caller-canceled context, or delegate rollback to pgx.BeginFunc
// or pgx.BeginTxFunc.
func uncheckedRollbacks(fset *token.FileSet, files []*ast.File) (violations []string, checked int) {
	for _, file := range files {
		ctxPkg := importName(file, "context")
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
				arg, ok := node.Args[0].(*ast.Ident)
				if !ok || arg.Name == "_" || !identBoundToBoundedRollbackCtx(arg.Name, stack, ctxPkg) {
					violations = append(violations, fmt.Sprintf("%s: Rollback argument is not bound to context.WithTimeout(context.WithoutCancel(...), ...)",
						fset.Position(node.Pos())))
				}
			}
			return true
		})
	}
	return violations, checked
}

func identBoundToBoundedRollbackCtx(name string, stack []ast.Node, ctxPkg string) bool {
	if ctxPkg == "" || ctxPkg == "_" {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		var recv *ast.FieldList
		var ftype *ast.FuncType
		var body *ast.BlockStmt
		switch fn := stack[i].(type) {
		case *ast.FuncDecl:
			recv = fn.Recv
			ftype = fn.Type
			body = fn.Body
		case *ast.FuncLit:
			ftype = fn.Type
			body = fn.Body
		default:
			continue
		}

		found, allBounded := checkFuncBindings(name, recv, ftype, body, ctxPkg)
		if found {
			return allBounded
		}
	}
	return false
}

func checkFuncBindings(name string, recv *ast.FieldList, ftype *ast.FuncType, body *ast.BlockStmt, ctxPkg string) (found, allBounded bool) {
	allBounded = true
	for _, list := range []*ast.FieldList{recv, ftype.Params, ftype.Results} {
		if fieldListBinds(list, name) {
			found = true
			allBounded = false
		}
	}
	if body == nil {
		return found, allBounded
	}

	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for idx, lhs := range stmt.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || id.Name != name {
					continue
				}
				found = true
				if idx != 0 || len(stmt.Rhs) != 1 || (stmt.Tok != token.DEFINE && stmt.Tok != token.ASSIGN) ||
					!isBoundedRollbackCtxExpr(stmt.Rhs[0], ctxPkg) {
					allBounded = false
				}
			}
		case *ast.ValueSpec:
			for idx, specName := range stmt.Names {
				if specName.Name != name {
					continue
				}
				found = true
				if idx != 0 || len(stmt.Values) != 1 || !isBoundedRollbackCtxExpr(stmt.Values[0], ctxPkg) {
					allBounded = false
				}
			}
		case *ast.RangeStmt:
			if id, ok := stmt.Key.(*ast.Ident); ok && id.Name == name {
				found = true
				allBounded = false
			}
			if id, ok := stmt.Value.(*ast.Ident); ok && id.Name == name {
				found = true
				allBounded = false
			}
		}
		return true
	})
	return found, allBounded
}

func fieldListBinds(list *ast.FieldList, name string) bool {
	if list == nil {
		return false
	}
	for _, field := range list.List {
		for _, id := range field.Names {
			if id.Name == name {
				return true
			}
		}
	}
	return false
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

func TestRollbackSourceCheck(t *testing.T) {
	cases := []struct {
		name           string
		src            string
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "case.go", tc.src, 0)
			require.NoError(t, err)

			violations, checked := uncheckedRollbacks(fset, []*ast.File{file})
			require.Len(t, violations, tc.wantViolations, "violations: %v", violations)
			require.Equal(t, tc.wantChecked, checked)
		})
	}
}
