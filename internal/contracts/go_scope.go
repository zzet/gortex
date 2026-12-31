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
		if goDeclaresName(stmt, name, src) {
			b.typ = stmt.ChildByFieldName("type")
			if values := stmt.ChildByFieldName("value"); values != nil {
				b.value = firstNamedChild(values)
			}
			return b, true, false
		}
	case "short_var_declaration", "range_clause", "receive_statement":
		left := stmt.ChildByFieldName("left")
		if left == nil {
			return goBinding{}, false, false
		}
		var values []*sitter.Node
		if right := stmt.ChildByFieldName("right"); right != nil && stmt.Type() == "short_var_declaration" {
			values = namedChildren(right)
		}
		for i, ident := range namedChildren(left) {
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

// isSyncMapReceiver reports whether this file declares the receiver of a method
// call as a sync.Map, whose Delete takes a key and registers no route.
func isSyncMapReceiver(fn, root *sitter.Node, src []byte) bool {
	op := fn.ChildByFieldName("operand")
	if op == nil {
		return false
	}
	switch op.Type() {
	case "identifier":
		name := op.Content(src)
		if b, ok := goLocalBinding(op, name, src); ok {
			return isSyncMapBinding(b, src)
		}
		for _, decl := range namedChildren(root) {
			if b, ok, _ := goStatementBinding(decl, name, src); ok {
				return isSyncMapBinding(b, src)
			}
		}
	case "selector_expression":
		if field := op.ChildByFieldName("field"); field != nil {
			return isSyncMapField(root, field.Content(src), src)
		}
	}
	return false
}

func isSyncMapBinding(b goBinding, src []byte) bool {
	if b.typ != nil {
		return strings.TrimPrefix(b.typ.Content(src), "*") == "sync.Map"
	}
	if b.value == nil {
		return false
	}
	value := strings.TrimPrefix(b.value.Content(src), "&")
	return value == "new(sync.Map)" || strings.HasPrefix(value, "sync.Map{")
}

// isSyncMapField reports whether every struct field called name in the file is
// a sync.Map. A name that two structs type differently stays undecided.
func isSyncMapField(root *sitter.Node, name string, src []byte) bool {
	declared, other := false, false
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		if n.Type() == "field_declaration" {
			for _, child := range namedChildren(n) {
				if child.Type() == "field_identifier" && child.Content(src) == name {
					if isSyncMapBinding(goBinding{typ: n.ChildByFieldName("type")}, src) {
						declared = true
					} else {
						other = true
					}
				}
			}
		}
		for _, child := range namedChildren(n) {
			walk(child)
		}
	}
	walk(root)
	return declared && !other
}
