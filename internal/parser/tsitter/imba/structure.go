package imba

import (
	"strings"

	"github.com/zzet/gortex/internal/parser/tsitter"
)

// Name unwraps the grammar's class and typed names. A type cast can be
// aliased to a typed identifier or parameter without any named children.
func Name(id *tsitter.Node, src []byte) string {
	if id == nil || id.IsMissing() || id.HasError() {
		return ""
	}
	switch id.Type() {
	case "class_name":
		return Name(id.NamedChild(0), src)
	case "typed_identifier", "typed_parameter":
		if name := id.ChildByFieldName("name"); name != nil {
			return Name(name, src)
		}
		if name, _, ok := strings.Cut(id.Content(src), "\\"); ok {
			return strings.TrimSpace(name)
		}
	case "identifier", "property_identifier", "tag_name", "decorated_method_name":
		return strings.TrimSpace(id.Content(src))
	}
	return ""
}

// Body returns a statement container for elision and chunking. For an
// indented do expression the grammar hides _statement_block, so the arrow
// itself contains the parameters followed by the individual body statements.
func Body(n *tsitter.Node) *tsitter.Node {
	if n.Type() == "variable_declarator" {
		n = n.ChildByFieldName("value")
		if n == nil || n.Type() != "arrow_function" {
			return nil
		}
	}
	body := n.ChildByFieldName("body")
	if body != nil {
		if body.Type() == "statement_block" {
			return body
		}
		if n.Type() == "arrow_function" && body.StartPoint().Row > n.StartPoint().Row {
			return n
		}
	}
	return nil
}
