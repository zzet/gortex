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
func emitRustVariantUses(root *sitter.Node, fileID, filePath string, module rustStdModule, result *parser.ExtractionResult) {
	src := module.src
	seen := map[string]*graph.Edge{}
	var literals map[rustLiteralKey]*graph.Edge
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
		prefix := "rust_variant::"
		// Struct patterns don't have a variant segment. Keep their complete
		// spelling for the same scope proof as Enum::Variant patterns.
		self := path == "Self"
		if !ok || !isRustCapitalized(rustLastPathSegment(typePath)) {
			if field != "" {
				return
			}
			switch n.Parent().Type() {
			case "struct_pattern", "tuple_struct_pattern", "struct_expression", "call_expression":
			default:
				return
			}
			if self {
				path = rustShapeSelf(n, src)
			}
			prefix, typePath = "rust_struct::", path
		} else if !isRustCapitalized(variant) {
			return
		}
		if strings.HasPrefix(path, "::") || !isRustCapitalized(rustLastPathSegment(typePath)) || strings.ContainsAny(path, "<>[]()") {
			return
		}
		head, _, qualified := strings.Cut(typePath, "::")
		if head == "Self" || head == "super" || !module.shapeCandidate(head, qualified) {
			return
		}
		// The resolver's import index is file-wide. A local use can shadow
		// a name here, but it does not apply to a sibling function.
		if scopes.mayShadow(n, head) {
			return
		}
		line := int(n.StartPoint().Row) + 1
		owner := rustVariantFunctionOwner(n, src, owners, fileID)
		if prefix == "rust_struct::" && !self {
			switch n.Parent().Type() {
			case "struct_expression", "call_expression":
				if literals == nil {
					literals = rustLiteralEdges(result.Edges)
				}
				if e := literals[rustLiteralKey{owner, line, rustLastPathSegment(path)}]; e != nil {
					markRustShapeSite(e, n, src)
					return
				}
			}
		}
		target := "unresolved::" + prefix + path
		if field != "" {
			target += "." + field
		}
		key := owner + "\x00" + target + "\x00" + strconv.Itoa(line)
		e := seen[key]
		if e == nil {
			e = &graph.Edge{From: owner, To: target, Kind: graph.EdgeReferences, FilePath: filePath, Line: line, Origin: graph.OriginASTInferred}
			seen[key] = e
			result.Edges = append(result.Edges, e)
		}
		if field == "" {
			markRustShapeSite(e, n, src)
		}
	}
	// One walk: imports and declarations apply to the whole file, so macro
	// paths are canonicalised after it has seen every use.
	var macros []*sitter.Node
	walkRustNodes(root, func(n *sitter.Node) bool {
		switch n.Type() {
		case "use_declaration":
			imports.addUse(n.ChildByFieldName("argument"), "")
		case "macro_definition":
			imports.decls[imports.text(n.ChildByFieldName("name"))] = n.Type()
			return false
		case "mod_item":
			imports.decls[imports.text(n.ChildByFieldName("name"))] = n.Type()
		case "call_expression":
			if fn := n.ChildByFieldName("function"); fn != nil && fn.Type() == "identifier" {
				if path := fn.Content(src); isRustCapitalized(path) {
					emit(path, "", fn)
				}
			}
		case "scoped_identifier":
			// Tuple constructors and unit variants don't have a struct body.
			if leaf := n.ChildByFieldName("name"); leaf != nil && isRustCapitalized(leaf.Content(src)) {
				switch n.Parent().Type() {
				case "call_expression", "match_pattern", "let_condition", "arguments", "return_expression", "let_declaration", "block", "match_arm", "field_initializer":
					emit(n.Content(src), "", n)
				}
			}
		case "struct_expression":
			name, body := n.ChildByFieldName("name"), n.ChildByFieldName("body")
			if name != nil && body != nil {
				path := name.Content(src)
				emit(path, "", name)
				if name.Type() != "scoped_type_identifier" {
					break
				}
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
			macros = append(macros, n)
			return false
		}
		return true
	})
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
		// A block's tail expression can also have a name (e.g. Packet { ... }).
		// Only declarations can shadow a type for the rest of the block.
		if strings.HasSuffix(item.Type(), "_item") || item.Type() == "extern_crate_declaration" {
			if name := item.ChildByFieldName("name"); name != nil {
				names[name.Content(s.src)] = true
			}
		}
	}
	for name := range uses.imports {
		names[name] = true
	}
	s.blocks[key] = names
	return names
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
