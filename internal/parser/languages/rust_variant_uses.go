package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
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
	imports := v.scope(root).rustStdModule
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
			key += "." + field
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
		seen[key] = true
		edge := &graph.Edge{From: owner, To: target, Kind: graph.EdgeReferences, FilePath: filePath, Line: line, Origin: graph.OriginASTInferred}
		result.Edges = append(result.Edges, edge)
		if field != "" {
			return
		}
		edge.Meta = map[string]any{"rust_value_path": resolved}
		v.emitParent(owner, typePath, parent, "", line, "rust_variant_enum::")
	}
	var macros []*sitter.Node
	var bare []rustVariantBare
	walkRustNodes(root, func(n *sitter.Node) bool {
		switch n.Type() {
		case "macro_definition":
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

// variantPath uses the same lexical imports as ordinary value references.
// A standard-library path is claimed but emits nothing. A bare type with
// no declaration or import keeps the ordinary static-access lookup.
func (v *rustValueUses) variantPath(n *sitter.Node, path string) (string, bool) {
	if strings.ContainsAny(path, " \t\n\r") {
		path = strings.Join(strings.Fields(path), "")
	}
	scope := v.scope(n.Parent())
	resolved := scope.expand(path)
	head, tail, _ := strings.Cut(strings.TrimPrefix(resolved, "::"), "::")
	switch head {
	case "std", "core", "alloc", "":
		return "", true
	}
	if !strings.Contains(tail, "::") && resolved == path {
		for ; scope != nil; scope = scope.outer {
			if scope.decls[head] != "" || scope.imports[head] != "" {
				return resolved, true
			}
		}
		return "", false
	}
	return resolved, true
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
