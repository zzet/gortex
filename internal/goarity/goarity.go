// Package goarity compares the number of arguments Go calls pass with the
// number their callee takes. It works on syntax alone and reports only what
// syntax can settle: a call it cannot judge is left out, never guessed.
package goarity

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
)

// Arity is how many arguments a Go function takes.
type Arity struct {
	// Params counts declared parameters, a variadic one included.
	Params   int
	Variadic bool
}

func (a Arity) String() string {
	n, qualifier := a.Params, ""
	if a.Variadic {
		n, qualifier = a.Params-1, "at least "
	}
	noun := "arguments"
	if n == 1 {
		noun = "argument"
	}
	return fmt.Sprintf("%s%d %s", qualifier, n, noun)
}

// Accepts reports whether a function of this arity can take c's arguments.
func (a Arity) Accepts(c Call) bool {
	switch {
	case c.Spread:
		return a.Variadic && c.Args == a.Params
	case a.Variadic:
		return c.Args >= a.Params-1
	default:
		return c.Args == a.Params
	}
}

// Func names one function or method declared in a file. Receiver is the bare
// receiver type name, empty for a function.
type Func struct {
	Receiver string
	Name     string
}

func (f Func) String() string {
	if f.Receiver == "" {
		return f.Name
	}
	return f.Receiver + "." + f.Name
}

// Change is a function present in both versions of a file whose arity differs.
type Change struct {
	Func
	Package string
	New     Arity
}

// Changes lists, in source order, the functions whose arity differs between
// two versions of a file. A version that does not parse yields an error.
func Changes(before, after []byte) ([]Change, error) {
	oldFile, err := parse(before)
	if err != nil {
		return nil, err
	}
	newFile, err := parse(after)
	if err != nil {
		return nil, err
	}
	old := make(map[Func]Arity)
	for _, decl := range oldFile.Decls {
		if fn, arity, ok := declared(decl); ok {
			old[fn] = arity
		}
	}
	var out []Change
	for _, decl := range newFile.Decls {
		fn, arity, ok := declared(decl)
		if !ok {
			continue
		}
		if was, existed := old[fn]; existed && was != arity {
			out = append(out, Change{Func: fn, Package: newFile.Name.Name, New: arity})
		}
	}
	return out, nil
}

func parse(src []byte) (*ast.File, error) {
	return parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
}

func declared(decl ast.Decl) (Func, Arity, bool) {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok || fn.Name.Name == "_" {
		return Func{}, Arity{}, false
	}
	out := Func{Name: fn.Name.Name}
	if fn.Recv != nil {
		if len(fn.Recv.List) != 1 {
			return Func{}, Arity{}, false
		}
		if out.Receiver = typeName(fn.Recv.List[0].Type); out.Receiver == "" {
			return Func{}, Arity{}, false
		}
	}
	params := fn.Type.Params
	arity := Arity{Params: params.NumFields()}
	if n := len(params.List); n > 0 {
		_, arity.Variadic = params.List[n-1].Type.(*ast.Ellipsis)
	}
	return out, arity, true
}

// typeName strips pointers, parentheses and type arguments off a named type.
func typeName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.Ident:
			return e.Name
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return ""
		}
	}
}

// Call is one call expression.
type Call struct {
	Line int
	Args int
	// Spread reports a call that ends in `xs...`.
	Spread bool
	// Unclear reports a call whose only argument is itself a call. That inner
	// call may return several values, so its argument count is unknown.
	Unclear bool
}

// Callee is the function calls are matched against.
type Callee struct {
	Func
	// Package is the callee's package name, and ImportPath the path other
	// packages import it by.
	Package    string
	ImportPath string
}

// Calls returns the calls in src that are written the way a call to callee
// would be. samePackage says whether src sits in the callee's directory.
//
// A function call is identified by its package, so the answer is exact. A
// method call names no type, so every call to a method of that name is
// returned and the caller must narrow them.
func Calls(src []byte, callee Callee, samePackage bool) ([]Call, error) {
	fset := token.NewFileSet()
	// Object resolution stays on: it tells a local variable that shadows the
	// function or the import from the real thing.
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return nil, err
	}
	imports := importNames(file, callee)
	bare := samePackage && file.Name.Name == callee.Package

	matches := func(fun ast.Expr) bool {
		switch f := fun.(type) {
		case *ast.Ident:
			return callee.Receiver == "" && bare && f.Name == callee.Name &&
				(f.Obj == nil || f.Obj.Kind == ast.Fun)
		case *ast.SelectorExpr:
			if f.Sel.Name != callee.Name {
				return false
			}
			x, isIdent := f.X.(*ast.Ident)
			if callee.Receiver == "" {
				return isIdent && x.Obj == nil && imports[x.Name]
			}
			// T.M(recv, …) and (*T).M(recv, …) take the receiver as an
			// argument, so counting them as method calls would be off by one.
			return typeName(f.X) != callee.Receiver
		}
		return false
	}

	var out []Call
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !matches(calledExpr(call.Fun)) {
			return true
		}
		_, nested := singleArg(call).(*ast.CallExpr)
		out = append(out, Call{
			Line:    fset.Position(call.Pos()).Line,
			Args:    len(call.Args),
			Spread:  call.Ellipsis.IsValid(),
			Unclear: nested,
		})
		return true
	})
	return out, nil
}

// calledExpr strips parentheses and explicit type arguments off a callee.
func calledExpr(expr ast.Expr) ast.Expr {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return expr
		}
	}
}

func singleArg(call *ast.CallExpr) ast.Expr {
	if len(call.Args) != 1 {
		return nil
	}
	return ast.Unparen(call.Args[0])
}

// importNames returns the names file refers to the callee's package by.
func importNames(file *ast.File, callee Callee) map[string]bool {
	names := make(map[string]bool)
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || callee.ImportPath == "" || path != callee.ImportPath {
			continue
		}
		if spec.Name != nil {
			names[spec.Name.Name] = true
		} else {
			names[callee.Package] = true
		}
	}
	return names
}
