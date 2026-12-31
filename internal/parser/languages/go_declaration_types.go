package languages

import (
	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// goDeclarationTypeRefs returns the base type of a field or variable
// declaration, looking through pointers, slices, arrays and generic
// instantiation. Map and channel elements and generic arguments are emitted
// separately by emitGoTypeArgReferences.
func goDeclarationTypeRefs(n *sitter.Node, src []byte, line int) []goDeferredTypeRef {
	for n != nil {
		switch n.Type() {
		case "type_identifier":
			return []goDeferredTypeRef{{typeName: n.Content(src), line: line, kind: graph.EdgeReferences}}
		case "qualified_type":
			pkg, name := n.ChildByFieldName("package"), n.ChildByFieldName("name")
			if pkg == nil || name == nil {
				return nil
			}
			return []goDeferredTypeRef{{typeName: name.Content(src), pkg: pkg.Content(src), line: line, kind: graph.EdgeReferences}}
		case "slice_type", "array_type":
			n = n.ChildByFieldName("element")
		case "generic_type":
			n = n.ChildByFieldName("type")
		case "pointer_type", "parenthesized_type":
			var inner *sitter.Node
			for i := 0; i < int(n.NamedChildCount()); i++ {
				c := n.NamedChild(i)
				if c != nil && c.Type() != "comment" {
					inner = c
					break
				}
			}
			n = inner
		default:
			return nil
		}
	}
	return nil
}
