package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// swiftWrappedCallee returns the called name where the grammar put an operator
// around the callee. The callee is the last operand: `x + y.map { }` calls
// y.map, `!a.contains { }` calls a.contains, `.number.notation(z)` calls
// notation, and `copy.append(x)`, read as a `copy` expression, calls append.
// ok is false when no name is called this way, and for `.name(x)`, an implicit
// member call.
func swiftWrappedCallee(head *sitter.Node, src []byte) (name, recv string, isMember, ok bool) {
	dot := ""
	for n := head; n != nil; {
		switch n.Type() {
		case "prefix_expression":
			if start := int(n.StartByte()); start < len(src) && src[start] == '.' {
				dot = swiftOwnershipWord(src[:start]) + "."
			}
			n = n.ChildByFieldName("target")
		case "additive_expression", "multiplicative_expression", "comparison_expression",
			"equality_expression", "conjunction_expression", "disjunction_expression",
			"infix_expression", "bitwise_operation":
			n = n.ChildByFieldName("rhs")
		case "nil_coalescing_expression":
			n = n.ChildByFieldName("if_nil")
		case "range_expression":
			n = n.ChildByFieldName("end")
		case "navigation_expression":
			count := int(n.NamedChildCount())
			if count < 2 {
				return "", "", false, false
			}
			suffix := n.NamedChild(count - 1).ChildByFieldName("suffix")
			if suffix == nil || suffix.Type() != "simple_identifier" {
				return "", "", false, false
			}
			return suffix.Content(src), dot + strings.TrimSpace(n.NamedChild(0).Content(src)), true, true
		case "simple_identifier":
			switch dot {
			case "":
				return n.Content(src), "", false, true
			case ".":
				return "", "", false, false
			}
			return n.Content(src), strings.TrimSuffix(dot, "."), true, true
		default:
			return "", "", false, false
		}
	}
	return "", "", false, false
}

// swiftOwnershipWord returns "copy" or "consume" when before ends in that word.
// The grammar reads it as a keyword even where a member follows it directly and
// it is therefore a variable.
func swiftOwnershipWord(before []byte) string {
	for _, word := range []string{"copy", "consume"} {
		rest := len(before) - len(word)
		if rest < 0 || string(before[rest:]) != word {
			continue
		}
		if rest == 0 || !isIdentByte(before[rest-1]) {
			return word
		}
	}
	return ""
}

// swiftArgsOnNextLine reports a generic call whose argument list starts on a
// later line than its type arguments end. Swift reads that as two expressions.
func swiftArgsOnNextLine(call *sitter.Node) bool {
	if call == nil {
		return false
	}
	var typeArgs *sitter.Node
	for i := 0; i < int(call.NamedChildCount()); i++ {
		switch c := call.NamedChild(i); c.Type() {
		case "type_arguments":
			typeArgs = c
		case "call_suffix":
			return typeArgs != nil && c.StartPoint().Row != typeArgs.EndPoint().Row
		}
	}
	return false
}
