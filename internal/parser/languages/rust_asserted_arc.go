package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

func (m *rustAssertionModule) recordArcImport(arg *sitter.Node) {
	if arg == nil {
		return
	}
	name := "Arc"
	path := m.text(arg)
	if arg.Type() == "use_as_clause" {
		path = m.text(arg.ChildByFieldName("path"))
		name = m.text(arg.ChildByFieldName("alias"))
		if name == "std" {
			m.stdShadowed = true
		}
	}
	if strings.TrimPrefix(path, "::") == "std::sync::Arc" && name != "" {
		m.arcNames[name] = true
	}
}

// Read the wrapper and inner constructor from syntax, not the last names in
// an expression. The resolver still has to prove what the inner new returns.
func (m rustAssertionModule) assertedArcConstructor(call *sitter.Node, shadow map[string]bool) string {
	if m.stdShadowed || shadow["std"] || shadow[""] {
		return ""
	}
	fn := call.ChildByFieldName("function")
	if fn == nil || fn.Type() != "scoped_identifier" || m.text(fn.ChildByFieldName("name")) != "new" {
		return ""
	}
	wrapper := m.text(fn.ChildByFieldName("path"))
	if shadow[wrapper] || (!m.arcNames[wrapper] && strings.TrimPrefix(wrapper, "::") != "std::sync::Arc") {
		return ""
	}
	args := call.ChildByFieldName("arguments")
	if args == nil || args.NamedChildCount() != 1 {
		return ""
	}
	inner := args.NamedChild(0)
	if inner.Type() != "call_expression" {
		return ""
	}
	constructor := inner.ChildByFieldName("function")
	if constructor == nil || constructor.Type() != "scoped_identifier" || m.text(constructor.ChildByFieldName("name")) != "new" {
		return ""
	}
	return rustAssertionType(m.text(constructor.ChildByFieldName("path")), shadow)
}
