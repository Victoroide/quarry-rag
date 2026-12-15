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

func TestResolveIdentifiersScopes(t *testing.T) {
	const src = `package p
import "github.com/jackc/pgx/v5"
var c = 1
func f(tx pgx.Tx) {
	if c > 0 {
		c := 2
		_ = c
	}
	_ = tx.Rollback(c)
	local := 1
	func() { local = 2 }()
	local, other := 3, 4
	_, _ = local, other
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

	// The unresolved pgx import does not stop identifiers from resolving.
	require.NotNil(t, identObject(info, named("tx")[1]))
}
