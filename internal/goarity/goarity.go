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
	// Constructors maps the functions of the new version that return Receiver
	// to which of their results it is.
	Constructors map[string]int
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
			out = append(out, Change{Func: fn, Package: newFile.Name.Name, New: arity,
				Constructors: constructors(newFile, fn.Receiver)})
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

// constructors finds the functions of file that return the named type.
func constructors(file *ast.File, typ string) map[string]int {
	out := make(map[string]int)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if typ == "" || !ok || fn.Recv != nil || fn.Type.Results == nil {
			continue
		}
		i := 0
		for _, field := range fn.Type.Results.List {
			if typeName(field.Type) == typ {
				out[fn.Name.Name] = i
				break
			}
			i += max(1, len(field.Names))
		}
	}
	return out
}

// typeName returns the name of a type declared in the same package, or "".
func typeName(expr ast.Expr) string {
	if id, ok := namedType(expr).(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// namedType strips pointers, parentheses and type arguments off a named type.
func namedType(expr ast.Expr) ast.Expr {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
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

// Call is one call expression.
type Call struct {
	Line int
	Args int
	// Spread reports a call that ends in `xs...`.
	Spread bool
	// Unclear reports a call whose only argument is itself a call. That inner
	// call may return several values, so its argument count is unknown.
	Unclear bool
	// Typed reports a method call whose receiver the file itself shows to be
	// of the callee's type.
	Typed bool
	// OnValue reports a method call on what is certainly a value. Otherwise
	// it may be a method expression such as (*T).M(recv, x), which passes the
	// receiver as an argument.
	OnValue bool
}

// Callee is the function calls are matched against.
type Callee struct {
	Func
	// Package is the callee's package name, and ImportPath the path other
	// packages import it by.
	Package    string
	ImportPath string
	// Constructors is Change.Constructors.
	Constructors map[string]int
}

// Calls returns the calls in src that are written the way a call to callee
// would be. samePackage says whether src sits in the callee's directory.
//
// A function call is identified by its package, so the answer is exact. A
// method call names no type, so every call to a method of that name is
// returned, and only the Typed ones are known to reach callee.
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
	recv := receivers{callee: callee, imports: imports, bare: bare, topLevel: topLevelDecls(file)}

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
			return true
		}
		return false
	}

	var out []Call
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fun := calledExpr(call.Fun)
		if !matches(fun) {
			return true
		}
		var typed, onValue bool
		if sel, ok := fun.(*ast.SelectorExpr); ok && callee.Receiver != "" {
			typed, onValue = recv.typed(sel.X, 0, map[any]bool{}), isValue(sel.X)
		}
		_, nested := singleArg(call).(*ast.CallExpr)
		out = append(out, Call{
			Line:    fset.Position(call.Pos()).Line,
			Args:    len(call.Args),
			Spread:  call.Ellipsis.IsValid(),
			Unclear: nested,
			Typed:   typed,
			OnValue: onValue,
		})
		return true
	})
	return out, nil
}

// receivers recognises, within one file, expressions of the callee's type.
type receivers struct {
	callee  Callee
	imports map[string]bool
	bare    bool
	// topLevel holds the types and functions the file declares outside any
	// function. One declared inside hides the package's own.
	topLevel map[any]bool
}

// names returns the name expr refers to, and whether it is written the way the
// file refers to a declaration of the callee's package.
func (r receivers) names(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name, r.bare && (e.Obj == nil || r.topLevel[e.Obj.Decl])
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		return e.Sel.Name, ok && x.Obj == nil && r.imports[x.Name]
	}
	return "", false
}

func (r receivers) isType(expr ast.Expr) bool {
	name, ok := r.names(namedType(expr))
	return ok && name == r.callee.Receiver
}

// typed reports whether result i of expr has the callee's receiver type. Only
// a type written in the file, or a constructor known to return it, is proof.
//
// seen holds the variables already followed to their initialiser. A file caught
// in the middle of an edit may define two by each other, or one by itself.
func (r receivers) typed(expr ast.Expr, i int, seen map[any]bool) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return r.typed(e.X, i, seen)
	case *ast.StarExpr:
		return r.typed(e.X, i, seen)
	case *ast.UnaryExpr:
		return e.Op == token.AND && r.typed(e.X, i, seen)
	case *ast.CompositeLit:
		return i == 0 && e.Type != nil && r.isType(e.Type)
	case *ast.TypeAssertExpr:
		return i == 0 && e.Type != nil && r.isType(e.Type)
	case *ast.CallExpr:
		if fn, ok := e.Fun.(*ast.Ident); ok && fn.Name == "new" && fn.Obj == nil && len(e.Args) == 1 {
			return i == 0 && r.isType(e.Args[0])
		}
		name, ok := r.names(calledExpr(e.Fun))
		result, known := r.callee.Constructors[name]
		return ok && known && result == i
	case *ast.Ident:
		if e.Obj == nil || e.Obj.Kind != ast.Var || seen[e.Obj] {
			return false
		}
		seen[e.Obj] = true
		switch decl := e.Obj.Decl.(type) {
		case *ast.Field:
			return r.isType(decl.Type)
		case *ast.ValueSpec:
			if decl.Type != nil {
				return r.isType(decl.Type)
			}
			for n, name := range decl.Names {
				if name.Name == e.Name {
					return r.assigned(decl.Values, len(decl.Names), n, seen)
				}
			}
		case *ast.AssignStmt:
			for n, left := range decl.Lhs {
				if id, ok := left.(*ast.Ident); ok && id.Name == e.Name {
					return r.assigned(decl.Rhs, len(decl.Lhs), n, seen)
				}
			}
		}
	}
	return false
}

// assigned is typed for the nth of count variables initialised from values.
func (r receivers) assigned(values []ast.Expr, count, n int, seen map[any]bool) bool {
	switch len(values) {
	case count:
		return r.typed(values[n], 0, seen)
	case 1:
		return r.typed(values[0], n, seen)
	}
	return false
}

func topLevelDecls(file *ast.File) map[any]bool {
	out := make(map[any]bool)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			out[d] = true
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				out[spec] = true
			}
		}
	}
	return out
}

// isValue reports whether syntax alone shows expr to be a value, not a type.
func isValue(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Obj != nil && e.Obj.Kind == ast.Var
	case *ast.SelectorExpr:
		return isValue(e.X)
	case *ast.ParenExpr:
		return isValue(e.X)
	case *ast.StarExpr:
		return isValue(e.X)
	case *ast.IndexExpr:
		return isValue(e.X)
	case *ast.CallExpr, *ast.CompositeLit, *ast.TypeAssertExpr, *ast.UnaryExpr:
		return true
	}
	return false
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
