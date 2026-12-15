package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"testing"

	"github.com/stretchr/testify/require"
)

// stubImporter gives every import an empty package, so that type checking
// resolves this package's own identifiers without loading its dependencies.
type stubImporter struct{}

func (stubImporter) Import(importPath string) (*types.Package, error) {
	pkg := types.NewPackage(importPath, path.Base(importPath))
	pkg.MarkComplete()
	return pkg, nil
}

// resolveIdentifiers type-checks files as one package and maps each identifier
// to the object it declares or uses. The errors that the empty imports cause
// are ignored: scopes and local objects resolve without them.
func resolveIdentifiers(fset *token.FileSet, files []*ast.File) *types.Info {
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: stubImporter{}, Error: func(error) {}}
	_, _ = conf.Check("p", fset, files, info)
	return info
}

func identObject(info *types.Info, id *ast.Ident) types.Object {
	if obj := info.Defs[id]; obj != nil {
		return obj
	}
	return info.Uses[id]
}

func enclosingFunc(stack []ast.Node) ast.Node {
	for i := len(stack) - 1; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			return stack[i]
		}
	}
	return nil
}

func enclosingLoops(stack []ast.Node) []ast.Node {
	var loops []ast.Node
	for _, n := range stack {
		switch n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			loops = append(loops, n)
		}
	}
	return loops
}

// gotoLoop is the source span from a label to a backward goto that targets it
// in the same function.
type gotoLoop struct {
	start token.Pos
	end   token.Pos
}

// backwardGotoLoops collects per-function regions from each label to any
// subsequent goto that targets it in the same function.
func backwardGotoLoops(files []*ast.File) map[ast.Node][]gotoLoop {
	type gotoJump struct {
		label string
		pos   token.Pos
		end   token.Pos
	}
	labels := map[ast.Node]map[string]token.Pos{}
	gotos := map[ast.Node][]gotoJump{}

	for _, file := range files {
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			stack = append(stack, n)

			fn := enclosingFunc(stack)
			if fn == nil {
				return true
			}
			switch node := n.(type) {
			case *ast.LabeledStmt:
				if node.Label == nil {
					return true
				}
				if labels[fn] == nil {
					labels[fn] = map[string]token.Pos{}
				}
				labels[fn][node.Label.Name] = node.Pos()
			case *ast.BranchStmt:
				if node.Tok == token.GOTO && node.Label != nil {
					gotos[fn] = append(gotos[fn], gotoJump{
						label: node.Label.Name,
						pos:   node.Pos(),
						end:   node.End(),
					})
				}
			}
			return true
		})
	}

	loops := map[ast.Node][]gotoLoop{}
	for fn, jumps := range gotos {
		fnLabels := labels[fn]
		for _, jump := range jumps {
			labelPos, ok := fnLabels[jump.label]
			if ok && labelPos < jump.pos {
				loops[fn] = append(loops[fn], gotoLoop{start: labelPos, end: jump.end})
			}
		}
	}
	return loops
}

func TestResolveIdentifiersScopes(t *testing.T) {
	const src = `package p
import (
	"context"
	"time"
	"github.com/jackc/pgx/v5"
)
var c = 1
func f(ctx context.Context, tx pgx.Tx) {
	if c > 0 {
		c := 2
		_ = c
	}
	_ = tx.Rollback(c)
	local := 1
	func() { local = 2 }()
	local, other := 3, 4
	_, _ = local, other
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	rbCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	_, _ = rbCtx, cancel
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "scopes.go", src, 0)
	require.NoError(t, err)
	info := resolveIdentifiers(fset, []*ast.File{file})

	named := func(name string) []*ast.Ident {
		var ids []*ast.Ident
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == name {
				ids = append(ids, id)
			}
			return true
		})
		return ids
	}

	// c: package declaration, test in the if condition, inner declaration,
	// inner use, then the Rollback argument after the block.
	cs := named("c")
	require.Len(t, cs, 5)
	pkgC, innerC := identObject(info, cs[0]), identObject(info, cs[2])
	require.NotNil(t, pkgC)
	require.NotNil(t, innerC)
	require.NotSame(t, pkgC, innerC, "a package variable and an inner-block variable of the same name are distinct objects")
	require.Same(t, pkgC, identObject(info, cs[1]))
	require.Same(t, innerC, identObject(info, cs[3]))
	require.Same(t, pkgC, identObject(info, cs[4]), "the Rollback argument resolves to the package variable")

	// local: declaration, write inside a closure, redeclaration by :=, use.
	locals := named("local")
	require.Len(t, locals, 4)
	declared := identObject(info, locals[0])
	require.NotNil(t, declared)
	for _, id := range locals[1:] {
		require.Same(t, declared, identObject(info, id), "%s at %s", id.Name, fset.Position(id.Pos()))
	}

	// cancel: declaration by := lands in Defs; reassignment by = lands in Uses.
	cancels := named("cancel")
	require.Len(t, cancels, 3)
	cancelObj := info.Defs[cancels[0]]
	require.NotNil(t, cancelObj)
	require.Nil(t, info.Defs[cancels[1]], "reassigned cancel is not a new definition")
	require.Same(t, cancelObj, info.Uses[cancels[1]], "reassigned cancel resolves through Uses")
	require.Same(t, cancelObj, info.Uses[cancels[2]])

	// The unresolved pgx import does not stop identifiers from resolving.
	require.NotNil(t, identObject(info, named("tx")[1]))
}

func TestBackwardGotoLoops(t *testing.T) {
	const src = `package p
func backward(ok bool) {
L:
	if ok {
		goto L
	}
}
func forward() {
	goto L
L:
}
func nested(ok bool) {
	if false {
		goto L
	}
L:
	func() {
	L:
		if ok {
			goto L
		}
	}()
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "goto.go", src, 0)
	require.NoError(t, err)

	funcs := map[string]*ast.FuncDecl{}
	var nestedLit *ast.FuncLit
	var backwardLabel *ast.LabeledStmt
	var backwardGoto *ast.BranchStmt
	var litLabel *ast.LabeledStmt
	var litGoto *ast.BranchStmt

	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)
		switch node := n.(type) {
		case *ast.FuncDecl:
			funcs[node.Name.Name] = node
		case *ast.FuncLit:
			nestedLit = node
		case *ast.LabeledStmt:
			if enclosingFunc(stack) == funcs["backward"] {
				backwardLabel = node
			} else if enclosingFunc(stack) == nestedLit {
				litLabel = node
			}
		case *ast.BranchStmt:
			if node.Tok != token.GOTO {
				return true
			}
			if enclosingFunc(stack) == funcs["backward"] {
				backwardGoto = node
			} else if enclosingFunc(stack) == nestedLit {
				litGoto = node
			}
		}
		return true
	})

	require.NotNil(t, nestedLit)
	require.NotNil(t, backwardLabel)
	require.NotNil(t, backwardGoto)
	require.NotNil(t, litLabel)
	require.NotNil(t, litGoto)

	loops := backwardGotoLoops([]*ast.File{file})
	require.Equal(t, []gotoLoop{{start: backwardLabel.Pos(), end: backwardGoto.End()}}, loops[funcs["backward"]])
	require.Empty(t, loops[funcs["forward"]])
	require.Empty(t, loops[funcs["nested"]], "a backward goto in a function literal must not create a region for the outer function")
	require.Equal(t, []gotoLoop{{start: litLabel.Pos(), end: litGoto.End()}}, loops[nestedLit])
}
