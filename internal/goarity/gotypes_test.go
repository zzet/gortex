package goarity

import (
	"go/ast"
	"go/types"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/testenv"
)

// TestTypedAgreesWithGoTypes checks Calls against the type checker on this
// repository's own code: every method call reported as Typed must really reach
// that method. A call Calls leaves untyped is only missed, so it is counted and
// not failed.
//
// Set GORTEX_TEST_DEEP=1 for the full set of packages, and -v for the counts.
func TestTypedAgreesWithGoTypes(t *testing.T) {
	patterns := []string{"./internal/config", "./internal/graph"}
	if testenv.Deep(t) {
		patterns = append(patterns, "./internal/daemon", "./internal/graph/store_sqlite", "./internal/hooks",
			"./internal/indexer", "./internal/query", "./internal/resolver", "./internal/search")
	}
	pkgs, err := packages.Load(&packages.Config{
		Dir: "../..",
		Mode: packages.NeedName | packages.NeedCompiledGoFiles | packages.NeedSyntax | packages.NeedImports |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedExportFile,
	}, patterns...)
	require.NoError(t, err)
	require.Len(t, pkgs, len(patterns))

	type method struct{ pkg, receiver, name string }
	callees := make(map[method]Callee)
	named := make(map[string][]method)
	for _, pkg := range pkgs {
		require.Empty(t, pkg.Errors, pkg.PkgPath)
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				fn, _, ok := declared(decl)
				if !ok || fn.Receiver == "" {
					continue
				}
				m := method{pkg.PkgPath, fn.Receiver, fn.Name}
				callees[m] = Callee{Func: fn, Package: pkg.Name, ImportPath: pkg.PkgPath,
					Constructors: constructors(file, fn.Receiver)}
				named[fn.Name] = append(named[fn.Name], m)
			}
		}
	}

	// called returns the method a selector calls, according to go/types.
	called := func(info *types.Info, sel *ast.SelectorExpr) (method, bool) {
		selection := info.Selections[sel]
		if selection == nil || selection.Kind() != types.MethodVal {
			return method{}, false
		}
		fn, ok := selection.Obj().(*types.Func)
		if !ok || fn.Pkg() == nil {
			return method{}, false
		}
		receiver := fn.Signature().Recv().Type()
		if ptr, ok := receiver.(*types.Pointer); ok {
			receiver = ptr.Elem()
		}
		typ, ok := receiver.(*types.Named)
		if !ok {
			return method{}, false
		}
		return method{fn.Pkg().Path(), typ.Obj().Name(), fn.Name()}, true
	}

	type site struct {
		method
		line int
	}
	calls, typed := 0, 0
	for _, pkg := range pkgs {
		for i, file := range pkg.Syntax {
			name := pkg.CompiledGoFiles[i]
			src, err := os.ReadFile(name)
			require.NoError(t, err)

			want := make(map[site]int)
			mentioned := make(map[string]bool)
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := calledExpr(call.Fun).(*ast.SelectorExpr)
				if !ok {
					return true
				}
				mentioned[sel.Sel.Name] = true
				if m, ok := called(pkg.TypesInfo, sel); ok && callees[m].Name != "" {
					want[site{m, pkg.Fset.Position(call.Pos()).Line}]++
					calls++
				}
				return true
			})

			for name := range mentioned {
				for _, m := range named[name] {
					got, err := Calls(src, callees[m], pkg.PkgPath == m.pkg)
					require.NoError(t, err)
					for _, call := range got {
						if !call.Typed {
							continue
						}
						at := site{m, call.Line}
						want[at]--
						assert.GreaterOrEqual(t, want[at], 0, "%s:%d does not call %s.%s",
							pkg.CompiledGoFiles[i], call.Line, m.pkg, callees[m].Func)
						typed++
					}
				}
			}
		}
	}
	require.NotZero(t, typed)
	t.Logf("%d of %d method calls recognised by syntax", typed, calls)
}
