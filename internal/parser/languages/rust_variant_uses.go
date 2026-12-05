package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// emitRustVariantUses preserves the enum, variant and optional payload field
// together. A field name alone is not enough to distinguish enum payloads.
func emitRustVariantUses(root *sitter.Node, ranges []funcRange, fileID, filePath string, src []byte, result *parser.ExtractionResult) {
	seen := map[string]bool{}
	imports := rustStdModule{src: src, imports: map[string]string{}, decls: map[string]string{}}
	walkRustNodes(root, func(n *sitter.Node) bool {
		switch n.Type() {
		case "use_declaration":
			imports.addUse(n.ChildByFieldName("argument"), "")
		case "macro_definition", "mod_item":
			imports.decls[imports.text(n.ChildByFieldName("name"))] = n.Type()
		}
		return n.Type() != "macro_invocation" && n.Type() != "macro_definition"
	})
	emit := func(path, field string, n *sitter.Node) {
		path = strings.Join(strings.Fields(path), "")
		typePath, variant, ok := splitRustLastPath(path)
		if !ok || strings.HasPrefix(typePath, "::") || !isRustCapitalized(rustLastPathSegment(typePath)) || !isRustCapitalized(variant) || strings.ContainsAny(path, "<>[]()") {
			return
		}
		head, _, _ := strings.Cut(typePath, "::")
		// The resolver's import index is file-wide. A local use can shadow
		// a name here, but it does not apply to a sibling function.
		if rustVariantScopeMayShadow(n, head, src) {
			return
		}
		line := int(n.StartPoint().Row) + 1
		owner := findEnclosingFunc(ranges, line)
		if owner == "" {
			owner = fileID
		}
		target := "unresolved::rust_variant::" + path
		if field != "" {
			target += "." + field
		}
		key := owner + "\x00" + target + "\x00" + strconv.Itoa(line)
		if !seen[key] {
			seen[key] = true
			result.Edges = append(result.Edges, &graph.Edge{From: owner, To: target, Kind: graph.EdgeReferences, FilePath: filePath, Line: line, Origin: graph.OriginASTInferred})
		}
	}
	walkRustNodes(root, func(n *sitter.Node) bool {
		switch n.Type() {
		case "struct_expression":
			name, body := n.ChildByFieldName("name"), n.ChildByFieldName("body")
			if name != nil && body != nil && name.Type() == "scoped_type_identifier" {
				path := name.Content(src)
				emit(path, "", name)
				for child := range body.NamedChildren() {
					var field *sitter.Node
					switch child.Type() {
					case "field_initializer":
						field = child.ChildByFieldName("field")
					case "shorthand_field_initializer":
						field = child.NamedChild(int(child.NamedChildCount()) - 1)
					}
					if field != nil {
						emit(path, field.Content(src), field)
					}
				}
			}
		case "struct_pattern", "tuple_struct_pattern":
			if name := n.ChildByFieldName("type"); name != nil {
				path := name.Content(src)
				emit(path, "", name)
				for child := range n.NamedChildren() {
					if child.Type() == "field_pattern" {
						if field := child.ChildByFieldName("name"); field != nil {
							emit(path, field.Content(src), field)
						}
					}
				}
			}
		case "macro_invocation":
			name := n.ChildByFieldName("macro")
			if name == nil {
				break
			}
			path := imports.canonical(name.Content(src))
			switch strings.TrimPrefix(strings.TrimPrefix(path, "std::"), "core::") {
			case "assert", "assert_eq", "assert_ne", "matches", "debug_assert", "debug_assert_eq", "debug_assert_ne":
				for child := range n.NamedChildren() {
					if child.Type() == "token_tree" {
						scanRustVariantTokens(child, src, emit)
					}
				}
			}
			return false
		}
		return true
	})
}

func rustVariantScopeMayShadow(n *sitter.Node, head string, src []byte) bool {
	for p := n.Parent(); p != nil && p.Type() != "source_file"; p = p.Parent() {
		if p.Type() != "block" && p.Type() != "declaration_list" {
			continue
		}
		bindings := rustStdModule{src: src, imports: map[string]string{}}
		for item := range p.NamedChildren() {
			if item.Type() == "use_declaration" {
				bindings.addUse(item.ChildByFieldName("argument"), "")
			}
			if name := item.ChildByFieldName("name"); name != nil && name.Content(src) == head {
				return true
			}
		}
		if _, named := bindings.imports[head]; named {
			return true
		}
		if _, glob := bindings.imports[""]; glob {
			return true
		}
	}
	return false
}

func splitRustLastPath(value string) (string, string, bool) {
	i := strings.LastIndex(value, "::")
	if i < 0 {
		return "", "", false
	}
	return value[:i], value[i+2:], true
}

func scanRustVariantTokens(tree *sitter.Node, src []byte, emit func(string, string, *sitter.Node)) {
	for i := 1; i < int(tree.ChildCount())-1; i++ {
		child := tree.Child(i)
		if child == nil || child.Type() != "token_tree" {
			continue
		}
		before := tree.Child(i - 1)
		// A nested macro's token tree is not part of the outer assertion's
		// expression grammar (e.g. assert_eq!(stringify!(T::V {}), ...)).
		if before != nil && before.Type() == "!" {
			continue
		}
		if first := child.Child(0); first != nil && first.Type() == "{" && before != nil && before.Type() == "identifier" {
			if path := rustMacroCallPath(tree, i-1, src); path != "" {
				emit(path, "", before)
				for j := 1; j+1 < int(child.ChildCount())-1; j++ {
					field, after, prev := child.Child(j), child.Child(j+1), child.Child(j-1)
					if field != nil && field.Type() == "identifier" && after != nil && prev != nil &&
						after.Type() == ":" && (prev.Type() == "{" || prev.Type() == ",") {
						emit(path, field.Content(src), field)
					}
				}
			}
		}
		scanRustVariantTokens(child, src, emit)
	}
}
