package languages

import (
	"slices"
	"strings"
	"unicode"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// rustScopedCallChain keeps the syntax of a qualified constructor receiver
// without the arguments, e.g. Settings::default.named. Treating the arguments
// as text could mistake a path inside an argument for the receiver's type.
func rustScopedCallChain(node *sitter.Node, src []byte) string {
	var hops []string
	for node != nil && node.Type() == "call_expression" && len(hops) < 16 {
		fn := node.ChildByFieldName("function")
		if fn == nil {
			return ""
		}
		switch fn.Type() {
		case "field_expression":
			field := fn.ChildByFieldName("field")
			if field == nil || field.Type() != "field_identifier" {
				return ""
			}
			hops = append(hops, field.Content(src))
			node = fn.ChildByFieldName("value")
		case "scoped_identifier":
			path, name := fn.ChildByFieldName("path"), fn.ChildByFieldName("name")
			if path == nil || name == nil {
				return ""
			}
			factory := name.Content(src)
			if factory != "default" && factory != "new" {
				return ""
			}
			owner := strings.Join(strings.Fields(path.Content(src)), "")
			base := owner
			if i := strings.LastIndex(owner, "::"); i >= 0 {
				base = owner[i+2:]
			}
			if !plainRustTypeName(base) {
				return ""
			}
			hops = append(hops, owner+"::"+factory)
			slices.Reverse(hops)
			return strings.Join(hops, ".")
		default:
			return ""
		}
	}
	return ""
}

func plainRustTypeName(value string) bool {
	if value == "" {
		return false
	}
	for i, r := range value {
		if i == 0 && !unicode.IsUpper(r) {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}
