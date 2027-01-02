package goanalysis

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"

	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/semantic"
)

// goUsePlan is a compiler-free in-memory projection grouped by package for
// bounded graph transactions. The measured dominant retention is the compiler
// AST/type graph; keeping this compact plan in memory avoids adding temporary-
// file I/O until profiling proves its residual heap is material.
type goUsePlan struct {
	packages [][]resolvedGoUse
	uses     int
	calls    semantic.LinkedCalls
}

func newGoUsePlan(packageCount int) *goUsePlan {
	return &goUsePlan{packages: make([][]resolvedGoUse, packageCount), calls: make(semantic.LinkedCalls)}
}

func (p *goUsePlan) setPackage(index int, uses []resolvedGoUse) {
	p.packages[index] = uses
	p.uses += len(uses)
}

// addCalls records what each `x.F(...)` call in pkg is linked to. The line is the
// one the call starts on, which is where the extractor puts its arguments; a use
// has the line of the name, a later one in a chain over several lines.
func (p *goUsePlan) addCalls(
	pkg *packages.Package,
	fset *token.FileSet,
	paths *graphPaths,
	funcIndex map[string]*fileFuncIndex,
	objToNode map[types.Object]string,
	externals *externalsAttribution,
) {
	for _, file := range pkg.Syntax {
		if file == nil {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || importNameInPath(pkg.TypesInfo, selector.X) {
				return true
			}
			pos, graphPath := paths.ofPos(fset, call.Pos())
			if graphPath == "" || funcIndex[graphPath] == nil {
				return true
			}
			callee, _ := pkg.TypesInfo.Uses[selector.Sel].(*types.Func)
			if sel := pkg.TypesInfo.Selections[selector]; sel != nil && sel.Kind() == types.MethodExpr {
				// T.Method(receiver, x): the arguments are one place off.
				callee = nil
			}
			p.calls.Add(graphPath, pos.Line, selector.Sel.Name, linkedFuncID(callee, objToNode, externals))
			return true
		})
	}
}

// importNameInPath reports whether x is a package that the extractor knows by
// name from its import path. The arguments of a call into one name the package,
// so they can't be mistaken for those of a method.
func importNameInPath(info *types.Info, x ast.Expr) bool {
	ident, ok := x.(*ast.Ident)
	if !ok {
		return false
	}
	pkgName, ok := info.Uses[ident].(*types.PkgName)
	return ok && (pkgName.Name() != pkgName.Imported().Name() || pkgName.Name() == path.Base(pkgName.Imported().Path()))
}

// linkedFuncID is the node a call of fn is linked to, or "".
func linkedFuncID(fn *types.Func, objToNode map[types.Object]string, externals *externalsAttribution) string {
	if fn == nil {
		return ""
	}
	if id, ok := objToNode[fn]; ok {
		return id
	}
	id := externals.resolveSymbol(fn)
	if id == "" || externals.projectedUse(fn, id) == nil {
		return ""
	}
	return id
}

func (p *goUsePlan) len() int {
	if p == nil {
		return 0
	}
	return p.uses
}

func (p *goUsePlan) release() {
	if p == nil {
		return
	}
	for i := range p.packages {
		clear(p.packages[i])
		p.packages[i] = nil
	}
	p.packages = nil
	p.uses = 0
	p.calls = nil
}
