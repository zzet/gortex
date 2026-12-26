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
func emitRustVariantUses(root *sitter.Node, fileID, filePath string, src []byte, result *parser.ExtractionResult) {
	seen := map[string]bool{}
	scopes := rustVariantScopes{src: src, blocks: map[rustVariantByteRange]map[string]bool{}}
	owners := make(map[rustVariantFunction]string)
	for _, n := range result.Nodes {
		if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			continue
		}
		key := rustVariantFunction{name: n.Name, start: n.StartLine, end: n.EndLine}
		if _, collision := owners[key]; collision {
			owners[key] = fileID
		} else {
			owners[key] = n.ID
		}
	}
	imports := rustStdModule{src: src, imports: map[string]string{}, decls: map[string]string{}}
	emit := func(path, field string, n *sitter.Node) {
		path = strings.Join(strings.Fields(path), "")
		typePath, variant, ok := splitRustLastPath(path)
		if !ok || strings.HasPrefix(typePath, "::") || !isRustCapitalized(rustLastPathSegment(typePath)) || !isRustCapitalized(variant) || strings.ContainsAny(path, "<>[]()") {
			return
		}
		head, _, _ := strings.Cut(typePath, "::")
		if head == "Self" || head == "super" {
			return // these owners are not modelled by the resolver
		}
		// The resolver's import index is file-wide. A local use can shadow
		// a name here, but it does not apply to a sibling function.
		if scopes.mayShadow(n, head) {
			return
		}
		line := int(n.StartPoint().Row) + 1
		owner := rustVariantFunctionOwner(n, src, owners, fileID)
		target := "unresolved::rust_variant::" + path
		if field != "" {
			target += "." + field
		}
		key := owner + "\x00" + target + "\x00" + strconv.Itoa(line)
		if !seen[key] {
			seen[key] = true
			result.Edges = append(result.Edges, &graph.Edge{From: owner, To: target, Kind: graph.EdgeReferences, FilePath: filePath, Line: line, Origin: graph.OriginASTInferred})
		}
		if field == "" {
			// Retain the parent enum as its own reference: resolving the
			// variant alone would lose the type a reader names here.
			enumTarget := "unresolved::rust_variant_enum::" + typePath
			enumKey := owner + "\x00" + enumTarget + "\x00" + strconv.Itoa(line)
			if !seen[enumKey] {
				seen[enumKey] = true
				result.Edges = append(result.Edges, &graph.Edge{From: owner, To: enumTarget, Kind: graph.EdgeReferences, FilePath: filePath, Line: line, Origin: graph.OriginASTInferred})
			}
		}
	}
	// One walk: imports and declarations apply to the whole file, so macro
	// paths are canonicalised after it has seen every use.
	var macros []*sitter.Node
	var bare []rustVariantBare
	walkRustNodes(root, func(n *sitter.Node) bool {
		switch n.Type() {
		case "use_declaration":
			imports.addUse(n.ChildByFieldName("argument"), "")
		case "macro_definition":
			imports.decls[imports.text(n.ChildByFieldName("name"))] = n.Type()
			return false
		case "mod_item":
			imports.decls[imports.text(n.ChildByFieldName("name"))] = n.Type()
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
			} else if name != nil && name.Type() == "type_identifier" {
				bare = append(bare, rustVariantBare{node: name, structExpr: n})
			}
		case "struct_pattern", "tuple_struct_pattern":
			if name := n.ChildByFieldName("type"); name != nil {
				if name.Type() == "type_identifier" {
					bare = append(bare, rustVariantBare{node: name, pattern: n})
				}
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
		case "scoped_identifier":
			// Unit variants (`Kind::Alpha`) and tuple variants
			// (`Kind::Gamma(..)`) spell the same Type::Variant path in
			// value position; the resolver only binds the edge when a
			// variant (or an associated const of that name) really
			// exists under the resolved type.
			if rustVariantScopedClaim(n, src) {
				emit(n.Content(src), "", n)
			}
		case "call_expression":
			if fn := n.ChildByFieldName("function"); fn != nil && fn.Type() == "identifier" && isRustCapitalized(fn.Content(src)) {
				bare = append(bare, rustVariantBare{node: fn, tupleCall: true})
			}
		case "identifier":
			if isRustCapitalized(n.Content(src)) && rustValueOperand(n) {
				bare = append(bare, rustVariantBare{node: n, unit: true})
			}
		case "macro_invocation":
			macros = append(macros, n)
			return false
		}
		return true
	})
	// Bare variant names (`Beta {}`, `Beta`, `Beta(..)`) only mean a variant
	// when an import binds the name to a Type::Variant path, so they are
	// resolved once every use in the file has been seen.
	for _, b := range bare {
		name := b.node.Content(src)
		path := imports.canonical(name)
		if path == name {
			continue
		}
		if _, _, ok := rustVariantPathShape(path); !ok {
			continue
		}
		if scopes.mayShadow(b.node, name) {
			continue
		}
		if (b.unit || b.tupleCall) && rustCallHasLocalBinding(b.node, name, src) {
			continue
		}
		emit(path, "", b.node)
		if b.structExpr != nil {
			if body := b.structExpr.ChildByFieldName("body"); body != nil {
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
		}
		if b.pattern != nil && b.pattern.Type() == "struct_pattern" {
			for child := range b.pattern.NamedChildren() {
				if child.Type() == "field_pattern" {
					if field := child.ChildByFieldName("name"); field != nil {
						emit(path, field.Content(src), field)
					}
				}
			}
		}
	}
	for _, n := range macros {
		name := n.ChildByFieldName("macro")
		if name == nil {
			continue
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
	}
}

type rustVariantFunction struct {
	name       string
	start, end int
}

// Identify the source by syntax ancestry instead of re-scanning every
// function range for each variant and field in a large test module.
func rustVariantFunctionOwner(n *sitter.Node, src []byte, owners map[rustVariantFunction]string, fileID string) string {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Type() != "function_item" {
			continue
		}
		if name := p.ChildByFieldName("name"); name != nil {
			key := rustVariantFunction{name: name.Content(src), start: int(p.StartPoint().Row) + 1, end: int(p.EndPoint().Row) + 1}
			if id := owners[key]; id != "" {
				return id
			}
		}
		break
	}
	return fileID
}

type rustVariantByteRange struct{ start, end uint32 }

type rustVariantScopes struct {
	src    []byte
	blocks map[rustVariantByteRange]map[string]bool
}

func (s rustVariantScopes) mayShadow(n *sitter.Node, head string) bool {
	for p := n.Parent(); p != nil && p.Type() != "source_file"; p = p.Parent() {
		if p.Type() == "block" || p.Type() == "declaration_list" {
			names := s.blockNames(p)
			if names[head] || names[""] { // empty name is the glob flag
				return true
			}
		}
	}
	return false
}

func (s rustVariantScopes) blockNames(block *sitter.Node) map[string]bool {
	key := rustVariantByteRange{start: block.StartByte(), end: block.EndByte()}
	if names, ok := s.blocks[key]; ok {
		return names
	}
	names := make(map[string]bool)
	uses := rustStdModule{src: s.src, imports: map[string]string{}}
	for item := range block.NamedChildren() {
		if item.Type() == "use_declaration" {
			uses.addUse(item.ChildByFieldName("argument"), "")
		}
		if name := item.ChildByFieldName("name"); name != nil {
			names[name.Content(s.src)] = true
		}
	}
	for name := range uses.imports {
		names[name] = true
	}
	s.blocks[key] = names
	return names
}

type rustVariantBare struct {
	node       *sitter.Node
	structExpr *sitter.Node
	pattern    *sitter.Node
	unit       bool
	tupleCall  bool
}

// rustVariantPathShape reports whether path spells Type::Variant with a
// capitalized type and variant. The resolver is the authority on whether
// the variant (or an associated const) exists under the resolved type.
func rustVariantPathShape(path string) (string, string, bool) {
	path = strings.Join(strings.Fields(path), "")
	typePath, variant, ok := splitRustLastPath(path)
	if !ok || strings.HasPrefix(typePath, "::") || !isRustCapitalized(rustLastPathSegment(typePath)) || !isRustCapitalized(variant) || strings.ContainsAny(path, "<>[]()") {
		return "", "", false
	}
	head, _, _ := strings.Cut(typePath, "::")
	if head == "Self" || head == "super" {
		return "", "", false
	}
	return typePath, variant, true
}

// rustVariantScopedClaim decides whether a scoped_identifier in value or
// pattern position names a variant (or an associated const) rather than a
// module path, a receiver, or an import.
func rustVariantScopedClaim(n *sitter.Node, src []byte) bool {
	if _, _, ok := rustVariantPathShape(n.Content(src)); !ok {
		return false
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "use_declaration", "scoped_use_list", "use_as_clause", "scoped_identifier", "scoped_type_identifier",
			"field_expression", "generic_function", "struct_expression", "type_cast_expression":
			return false
		case "source_file":
			return true
		}
	}
	return true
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
			if path, absolute := rustMacroQualifiedPath(tree, i-1, src); path != "" && !absolute {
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
