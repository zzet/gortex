package languages

import sitter "github.com/zzet/gortex/internal/parser/tsitter"

// rustSelfFieldReceiver recognizes parsed named fields on self, including
// multiline chains. Method calls, indexing, and other expressions are not
// declarations that a field walk can follow.
func rustSelfFieldReceiver(n *sitter.Node, src []byte) string {
	if n == nil || n.Type() != "field_expression" {
		return ""
	}
	var fields []string
	for n != nil && n.Type() == "field_expression" && len(fields) < 16 {
		field := n.ChildByFieldName("field")
		if field == nil || field.Type() != "field_identifier" {
			return ""
		}
		fields = append(fields, field.Content(src))
		n = n.ChildByFieldName("value")
	}
	if n == nil || n.Type() != "self" {
		return ""
	}
	out := "self"
	for i := len(fields) - 1; i >= 0; i-- {
		out += "." + fields[i]
	}
	return out
}

func rustAtFileRoot(n *sitter.Node) bool {
	return n != nil && n.Parent() != nil && n.Parent().Type() == "source_file"
}
