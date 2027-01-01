package contracts

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// goBinding is what the source says about one declared name: its written type,
// or the expression it was initialised with when no type is written.
type goBinding struct {
	typ   *sitter.Node
	value *sitter.Node
}

// goLocalBinding finds the parameter or local variable that name refers to at
// the position of use. A local const ends the search unfound, because its value
// is a constant the caller may still dereference.
func goLocalBinding(use *sitter.Node, name string, src []byte) (goBinding, bool) {
	at := use.StartByte()
	for scope := use.Parent(); scope != nil && scope.Type() != "source_file"; scope = scope.Parent() {
		switch scope.Type() {
		case "function_declaration", "method_declaration", "func_literal":
			for _, field := range []string{"receiver", "parameters", "result"} {
				list := scope.ChildByFieldName(field)
				if list == nil || list.Type() != "parameter_list" {
					continue
				}
				for _, param := range namedChildren(list) {
					if goDeclaresName(param, name, src) {
						return goBinding{typ: param.ChildByFieldName("type")}, true
					}
				}
			}
			continue
		case "type_switch_statement":
			for _, alias := range goListItems(scope.ChildByFieldName("alias")) {
				if alias.Content(src) == name {
					return goBinding{}, true
				}
			}
		}
		// Walk the earlier children from the nearest one so a redeclaration wins.
		children := namedChildren(scope)
		for i := len(children) - 1; i >= 0; i-- {
			child := children[i]
			if child.EndByte() > at {
				continue
			}
			b, found, isConst := goStatementBinding(child, name, src)
			if isConst {
				return goBinding{}, false
			}
			if found {
				return b, true
			}
		}
	}
	return goBinding{}, false
}

// goStatementBinding reports how one statement or clause declares name.
func goStatementBinding(stmt *sitter.Node, name string, src []byte) (b goBinding, found, isConst bool) {
	switch stmt.Type() {
	case "const_declaration":
		for _, spec := range namedChildren(stmt) {
			if goDeclaresName(spec, name, src) {
				return goBinding{}, false, true
			}
		}
	case "var_declaration", "var_spec_list":
		for _, child := range namedChildren(stmt) {
			if b, found, _ = goStatementBinding(child, name, src); found {
				return b, true, false
			}
		}
	case "var_spec":
		index := 0
		for _, ident := range namedChildren(stmt) {
			if ident.Type() != "identifier" {
				continue
			}
			if ident.Content(src) == name {
				b.typ = stmt.ChildByFieldName("type")
				if values := goListItems(stmt.ChildByFieldName("value")); index < len(values) {
					b.value = values[index]
				}
				return b, true, false
			}
			index++
		}
	case "short_var_declaration", "range_clause", "receive_statement":
		left := stmt.ChildByFieldName("left")
		if left == nil {
			return goBinding{}, false, false
		}
		var values []*sitter.Node
		if right := stmt.ChildByFieldName("right"); right != nil && stmt.Type() == "short_var_declaration" {
			values = goListItems(right)
		}
		for i, ident := range goListItems(left) {
			if ident.Type() == "identifier" && ident.Content(src) == name {
				if i < len(values) {
					b.value = values[i]
				}
				return b, true, false
			}
		}
	case "for_clause":
		if init := stmt.ChildByFieldName("initializer"); init != nil {
			return goStatementBinding(init, name, src)
		}
	}
	return goBinding{}, false, false
}

// goDeclaresName reports whether a parameter, var or const spec declares name.
// Its names are the identifier children; the type and value are other kinds or
// sit under their own field.
func goDeclaresName(spec *sitter.Node, name string, src []byte) bool {
	for _, child := range namedChildren(spec) {
		if child.Type() == "identifier" && child.Content(src) == name {
			return true
		}
	}
	return false
}

// goListItems returns the entries of an expression list without its comments.
func goListItems(list *sitter.Node) []*sitter.Node {
	var out []*sitter.Node
	for _, child := range namedChildren(list) {
		if child.Type() != "comment" {
			out = append(out, child)
		}
	}
	return out
}

// isSyncMapDelete reports whether fn is the Delete method of a value this file
// shows to be a sync.Map, which takes a key and registers no route. A receiver
// whose type cannot be followed from the file is left alone.
func isSyncMapDelete(fn, root *sitter.Node, src []byte) bool {
	op, method := fn.ChildByFieldName("operand"), fn.ChildByFieldName("field")
	if op == nil || method == nil || method.Content(src) != "Delete" {
		return false
	}
	return isSyncMapType(goTypeOf(op, root, src, 0), src)
}

func isSyncMapType(typ *sitter.Node, src []byte) bool {
	return typ != nil && strings.TrimPrefix(typ.Content(src), "*") == "sync.Map"
}

// goMaxTypeDepth bounds the walk through selectors and named types.
const goMaxTypeDepth = 8

// goTypeOf returns the type written for expr: on its declaration, in its
// initializer, or on the field it selects. It returns nil when unknown.
func goTypeOf(expr, root *sitter.Node, src []byte, depth int) *sitter.Node {
	if expr == nil || depth > goMaxTypeDepth {
		return nil
	}
	switch expr.Type() {
	case "identifier":
		name := expr.Content(src)
		b, found := goLocalBinding(expr, name, src)
		if !found {
			for _, decl := range namedChildren(root) {
				if b, found, _ = goStatementBinding(decl, name, src); found {
					break
				}
			}
		}
		if b.typ != nil {
			return b.typ
		}
		return goValueType(b.value, src)
	case "selector_expression":
		owner := goStructType(goTypeOf(expr.ChildByFieldName("operand"), root, src, depth+1), src, depth+1)
		field := expr.ChildByFieldName("field")
		if owner == nil || field == nil {
			return nil
		}
		for _, list := range namedChildren(owner) {
			for _, decl := range namedChildren(list) {
				for _, child := range namedChildren(decl) {
					if child.Type() == "field_identifier" && child.Content(src) == field.Content(src) {
						return decl.ChildByFieldName("type")
					}
				}
			}
		}
	}
	return nil
}

// goValueType returns the type spelled out by an initializer: T{}, &T{} or new(T).
func goValueType(value *sitter.Node, src []byte) *sitter.Node {
	if value == nil {
		return nil
	}
	switch value.Type() {
	case "composite_literal":
		return value.ChildByFieldName("type")
	case "unary_expression":
		operand := value.ChildByFieldName("operand")
		if operand != nil && operand.Type() == "composite_literal" && strings.HasPrefix(value.Content(src), "&") {
			return operand.ChildByFieldName("type")
		}
	case "call_expression":
		if fn := value.ChildByFieldName("function"); fn != nil && fn.Content(src) == "new" {
			return firstNamedChild(value.ChildByFieldName("arguments"))
		}
	}
	return nil
}

// goStructType follows a type to the struct declared for it in this file,
// taking the nearest declaration of a name.
func goStructType(typ *sitter.Node, src []byte, depth int) *sitter.Node {
	if typ == nil || depth > goMaxTypeDepth {
		return nil
	}
	switch typ.Type() {
	case "struct_type":
		return typ
	case "pointer_type", "parenthesized_type":
		return goStructType(firstNamedChild(typ), src, depth+1)
	case "generic_type":
		return goStructType(typ.ChildByFieldName("type"), src, depth+1)
	case "type_identifier", "identifier":
		name := typ.Content(src)
		for scope := typ.Parent(); scope != nil; scope = scope.Parent() {
			for _, decl := range namedChildren(scope) {
				if decl.Type() != "type_declaration" {
					continue
				}
				for _, spec := range namedChildren(decl) {
					if n := spec.ChildByFieldName("name"); n != nil && n.Content(src) == name {
						return goStructType(spec.ChildByFieldName("type"), src, depth+1)
					}
				}
			}
		}
	}
	return nil
}
