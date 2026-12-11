package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Formatting captures name bindings; {:?} selects Debug, and {{...}} is
// literal text. Only direct statements in a proven Err(binding) arm qualify.
func (m rustStdModule) emitCapturedDisplay(root *sitter.Node, emit func(*sitter.Node, string, string)) {
	walkRustNodes(root, func(n *sitter.Node) bool {
		if n.Type() != "function_item" {
			return n.Type() != "mod_item"
		}
		body := n.ChildByFieldName("body")
		if body == nil {
			return false
		}
		shadow := m.fnShadow(n)
		walkRustNodes(body, func(match *sitter.Node) bool {
			if match.Type() != "match_expression" {
				return match.Type() != "function_item" && match.Type() != "macro_invocation" && match.Type() != "closure_expression"
			}
			called := m.localCall(match.ChildByFieldName("value"), shadow)
			if called == nil || called.ChildByFieldName("type_parameters") != nil || shadow["Err"] || shadow["log"] || shadow["warn"] {
				return true
			}
			errType := m.resultErrorType(called.ChildByFieldName("return_type"))
			id := m.impls["Display::"+errType]
			arms := match.ChildByFieldName("body")
			if id == "" || arms == nil {
				return true
			}
			for arm := range arms.NamedChildren() {
				binding := m.errBinding(arm.ChildByFieldName("pattern"))
				if binding == "" {
					continue
				}
				stmt := arm.ChildByFieldName("value")
				if stmt != nil && stmt.Type() == "block" {
					stmt = stmt.NamedChild(0)
				}
				if stmt != nil && stmt.Type() == "expression_statement" {
					stmt = stmt.NamedChild(0)
				}
				if m.formatsCapture(stmt, binding, shadow) {
					emit(stmt, id, "display_capture")
				}
			}
			return true
		})
		return false
	})
}

func (m rustStdModule) resultErrorType(n *sitter.Node) string {
	if n == nil || n.Type() != "generic_type" {
		return ""
	}
	name := m.canonical(m.text(n.ChildByFieldName("type")))
	args := n.ChildByFieldName("type_arguments")
	if (name != "Result" && name != "std::result::Result" && name != "core::result::Result") || args == nil || args.NamedChildCount() != 2 {
		return ""
	}
	errType := args.NamedChild(1)
	typ := m.text(errType)
	if errType == nil || errType.Type() != "type_identifier" || !isRustCapitalized(typ) {
		return ""
	}
	return typ
}

func (m rustStdModule) errBinding(n *sitter.Node) string {
	if n == nil || n.Type() != "match_pattern" || n.NamedChildCount() != 1 {
		return ""
	}
	n = n.NamedChild(0)
	if n == nil || n.Type() != "tuple_struct_pattern" || n.NamedChildCount() != 2 || m.canonical(m.text(n.ChildByFieldName("type"))) != "Err" {
		return ""
	}
	if binding := n.NamedChild(1); binding != nil && binding.Type() == "identifier" {
		return m.text(binding)
	}
	return ""
}

func (m rustStdModule) formatsCapture(n *sitter.Node, binding string, shadow map[string]bool) bool {
	if n == nil || n.Type() != "macro_invocation" {
		return false
	}
	path := m.text(n.ChildByFieldName("macro"))
	head, _, _ := strings.Cut(path, "::")
	if shadow[head] || m.canonical(path) != "log::warn" {
		return false
	}
	args := n.NamedChild(int(n.NamedChildCount()) - 1)
	if args == nil || args.Type() != "token_tree" || args.NamedChildCount() != 1 {
		return false
	}
	literal := args.NamedChild(0)
	if literal == nil || literal.Type() != "string_literal" {
		return false
	}
	format := m.text(literal)
	for i := 0; i < len(format); i++ {
		if format[i] != '{' {
			continue
		}
		if i+1 < len(format) && format[i+1] == '{' {
			i++
			continue
		}
		end := strings.IndexByte(format[i+1:], '}')
		if end < 0 {
			break
		}
		if format[i+1:i+1+end] == binding {
			return true
		}
		i += end + 1
	}
	return false
}
