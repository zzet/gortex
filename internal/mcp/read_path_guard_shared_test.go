package mcp

import (
	"go/ast"
	"go/token"
	"strconv"
)

// packageRefs maps every function declared in files, by bare name, to the
// names its body references, called or passed as a value, and every tool
// registered with addTool or addControlTool, as "tool:<name>", to the names
// its handler expression references. Methods of different types that share a
// name merge, which can only over-report a path. The walk of
// TestClosedToolsReadOnlyDeclaredArgs runs on this graph, so its baseline
// depends on this precision: a change here can add or remove argReadBaseline
// rows.
func packageRefs(files map[string]*ast.File) map[string]map[string]bool {
	refs := make(map[string]map[string]bool)
	collect := func(key string, n ast.Node) {
		set := refs[key]
		if set == nil {
			set = make(map[string]bool)
			refs[key] = set
		}
		ast.Inspect(n, func(n ast.Node) bool {
			if ident, ok := n.(*ast.Ident); ok {
				set[ident.Name] = true
			}
			return true
		})
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			collect(fn.Name.Name, fn.Body)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 2 {
					return true
				}
				register, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (register.Sel.Name != "addTool" && register.Sel.Name != "addControlTool") {
					return true
				}
				tool, ok := call.Args[0].(*ast.CallExpr)
				if !ok || len(tool.Args) == 0 {
					return true
				}
				lit, ok := tool.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if name, err := strconv.Unquote(lit.Value); err == nil {
					collect("tool:"+name, call.Args[1])
				}
				return true
			})
		}
	}
	return refs
}
