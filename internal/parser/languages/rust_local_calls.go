package languages

import sitter "github.com/zzet/gortex/internal/parser/tsitter"

// rustCallHasLocalBinding checks bare, parsed calls against ordinary let
// bindings in enclosing blocks and the parameters of enclosing functions
// or closures. A let's binding is not in scope in its own initializer.
// This does not resolve the value stored in the binding.
func rustCallHasLocalBinding(call *sitter.Node, name string, src []byte) bool {
	paramsBind := func(fn *sitter.Node) bool {
		params := fn.ChildByFieldName("parameters")
		if params == nil {
			return false
		}
		for param := range params.NamedChildren() {
			if param.Type() == "parameter" {
				param = param.ChildByFieldName("pattern")
			}
			if rustPatternBinds(param, name, src) {
				return true
			}
		}
		return false
	}
	for child := call; child != nil; {
		parent := child.Parent()
		if parent == nil {
			break
		}
		switch parent.Type() {
		case "block":
			for previous := range parent.NamedChildren() {
				if previous.StartByte() >= child.StartByte() {
					break
				}
				if previous.Type() == "let_declaration" && rustPatternBinds(previous.ChildByFieldName("pattern"), name, src) {
					return true
				}
			}
		case "function_item":
			// Nested named functions cannot capture the surrounding locals.
			return paramsBind(parent)
		case "closure_expression":
			if paramsBind(parent) {
				return true
			}
		}
		child = parent
	}
	return false
}

func rustPatternBinds(pattern *sitter.Node, name string, src []byte) bool {
	if pattern == nil {
		return false
	}
	var typ *sitter.Node
	switch pattern.Type() {
	case "identifier", "shorthand_field_identifier":
		return pattern.Content(src) == name
	case "field_pattern":
		if sub := pattern.ChildByFieldName("pattern"); sub != nil {
			return rustPatternBinds(sub, name, src)
		}
		field := pattern.ChildByFieldName("name")
		return field != nil && field.Type() == "shorthand_field_identifier" && field.Content(src) == name
	case "struct_pattern", "tuple_struct_pattern":
		typ = pattern.ChildByFieldName("type")
	case "tuple_pattern", "mut_pattern", "ref_pattern", "reference_pattern", "captured_pattern", "slice_pattern", "or_pattern":
	default:
		return false
	}
	for child := range pattern.NamedChildren() {
		if (typ == nil || !child.Equal(typ)) && rustPatternBinds(child, name, src) {
			return true
		}
	}
	return false
}
