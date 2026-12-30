package languages

import (
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

func jsReservedIDs(root *sitter.Node, filePath string, src []byte) map[string]bool {
	reserved := map[string]bool{}
	reserve := func(decl *sitter.Node) {
		if name := decl.ChildByFieldName("name"); name != nil && name.Type() == "identifier" {
			reserved[filePath+"::"+name.Content(src)] = true
		}
	}
	for i, n := 0, int(root.NamedChildCount()); i < n; i++ {
		decl := root.NamedChild(i)
		if decl != nil && decl.Type() == "export_statement" {
			decl = decl.ChildByFieldName("declaration")
		}
		if decl == nil {
			continue
		}
		switch decl.Type() {
		case "function_declaration", "class_declaration":
			reserve(decl)
		case "lexical_declaration", "variable_declaration":
			for j, m := 0, int(decl.NamedChildCount()); j < m; j++ {
				if c := decl.NamedChild(j); c != nil && c.Type() == "variable_declarator" {
					reserve(c)
				}
			}
		}
	}
	return reserved
}

// jsFunctionID gives the plain ID to the top-level declaration of a reserved
// name. Releasing the reservation lets that declaration claim the ID even when a
// nested function of the same name came first and marked it as taken.
func jsFunctionID(seen, reserved map[string]bool, baseID, name string, def *parser.CapturedNode, src []byte) (id string, ok bool) {
	if reserved[baseID] {
		if jsDeclaresTopLevelName(def.Node, name, src) {
			delete(reserved, baseID)
			delete(seen, baseID)
		} else {
			seen[baseID] = true
		}
	}
	return disambiguateIDAt(seen, baseID, def.StartLine+1, int(def.Node.StartPoint().Column))
}

func jsDeclaresTopLevelName(def *sitter.Node, name string, src []byte) bool {
	if def.Type() != "function_expression" {
		return jsIsTopLevelDeclaration(def)
	}
	for p := def.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "variable_declarator":
			bound, decl := p.ChildByFieldName("name"), p.Parent()
			return bound != nil && bound.Content(src) == name && decl != nil && jsIsTopLevelDeclaration(decl)
		case "statement_block", "class_body", "object", "arrow_function", "program":
			return false
		}
	}
	return false
}
