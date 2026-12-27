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
	literalEdge := func(owner string, line int, path string) *graph.Edge {
		if literals == nil {
			literals = rustLiteralEdges(result.Edges)
		}
		return literals[rustLiteralKey{owner, line, rustLastPathSegment(path)}]
	}
	scopes := rustVariantScopes{root: &module, blocks: map[rustVariantByteRange]*rustStdModule{}}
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
		bound := scopes.shapePath(n, typePath)
		if bound == "" && (prefix != "rust_struct::" || self || n.Parent().Type() != "struct_expression") {
			return
		}
		line := int(n.StartPoint().Row) + 1
		owner := rustVariantFunctionOwner(n, src, owners, fileID)
		if bound == "" {
			// A raw instantiation may still resolve by name. Preserve the
			// literal syntax as a lead, not proof of this binding.
			if e := literalEdge(owner, line, path); e != nil {
				if e.Meta == nil {
					e.Meta = make(map[string]any)
				}
				e.Meta["rust_unclassified_literal"] = true
			}
			return
		}
		if bound != typePath {
			// A generic instantiation only knows the leaf name. Keep the
			// site on a path-checked reference, never on a namesake.
			path = bound + path[len(typePath):]
		} else if prefix == "rust_struct::" && !self {
			switch n.Parent().Type() {
			case "struct_expression", "call_expression":
				if e := literalEdge(owner, line, path); e != nil {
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
	root   *rustStdModule
	blocks map[rustVariantByteRange]*rustStdModule
}

func (s rustVariantScopes) blockBindings(block *sitter.Node) *rustStdModule {
	key := rustVariantByteRange{start: block.StartByte(), end: block.EndByte()}
	if scope := s.blocks[key]; scope != nil {
		return scope
	}
	scope := &rustStdModule{src: s.root.src}
	for item := range block.NamedChildren() {
		if item.Type() == "use_declaration" {
			if scope.imports == nil {
				scope.imports = make(map[string]string)
			}
			scope.addUse(item.ChildByFieldName("argument"), "")
		}
		// A block's tail expression can also have a name (e.g. Packet { ... }).
		// Only declarations can shadow a type for the rest of the block.
		if strings.HasSuffix(item.Type(), "_item") || item.Type() == "extern_crate_declaration" {
			if name := item.ChildByFieldName("name"); name != nil {
				if scope.decls == nil {
					scope.decls = make(map[string]string)
				}
				local, kind := name.Content(scope.src), item.Type()
				if _, exists := scope.decls[local]; exists {
					kind = ""
				}
				scope.decls[local] = kind
			}
		}
	}
	s.blocks[key] = scope
	return scope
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
