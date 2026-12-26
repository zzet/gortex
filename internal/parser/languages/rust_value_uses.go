package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Rust resolves use trees at the enclosing block or module, not file-wide.
// Cache each scope once, including declarations after the expression.
type rustValueUses struct {
	src    []byte
	scopes map[rustVariantByteRange]rustStdModule
	seen   map[string]bool
	consts map[rustVariantFunction]string
	result *parser.ExtractionResult
}

func (v *rustValueUses) scope(n *sitter.Node) rustStdModule {
	key := rustVariantByteRange{start: n.StartByte(), end: n.EndByte()}
	if m, ok := v.scopes[key]; ok {
		return m
	}
	m := rustStdModule{src: v.src, imports: make(map[string]string), decls: make(map[string]string)}
	for item := range n.NamedChildren() {
		switch item.Type() {
		case "use_declaration":
			arg := item.ChildByFieldName("argument")
			// Keep one unconditional glob's prefix in addUse's wildcard slot.
			// Another glob (even in a group) clears it as ambiguous.
			if arg != nil && arg.Type() == "use_wildcard" {
				if _, seen := m.imports[""]; !seen && len(rustCollectAttributes(item)) == 0 {
					m.imports[""] = strings.TrimSuffix(m.text(arg), "*")
					continue
				}
			}
			m.addUse(arg, "")
		case "mod_item", "struct_item", "enum_item", "type_item", "const_item", "static_item", "function_item":
			m.decls[m.text(item.ChildByFieldName("name"))] = item.Type()
		}
	}
	if v.scopes == nil {
		v.scopes = make(map[rustVariantByteRange]rustStdModule)
	}
	v.scopes[key] = m
	return m
}

func (v *rustValueUses) path(n *sitter.Node, raw string) string {
	if strings.HasPrefix(raw, "::") {
		return raw
	}
	head, tail, qualified := strings.Cut(raw, "::")
	parent := n.Parent()
	allowGlob := !qualified && parent.Type() == "struct_expression"
	for p := parent; p != nil; p = p.Parent() {
		switch p.Type() {
		case "source_file", "block":
		case "declaration_list":
			if parent := p.Parent(); parent == nil || parent.Type() != "mod_item" {
				continue
			}
		default:
			continue
		}
		m := v.scope(p)
		binding, imported := m.imports[head]
		if allowGlob && !imported && m.decls[head] == "" {
			if prefix, glob := m.imports[""]; glob {
				if prefix == "" {
					return raw // no single source; don't try an outer glob
				}
				binding, imported = prefix+head, true
			}
		}
		if imported {
			allowGlob = false
			if binding == "" || m.decls[head] != "" {
				return ""
			}
			if qualified {
				binding += "::" + tail
			}
			raw = binding
			if strings.ContainsAny(raw, " \t\r\n") {
				raw = strings.Join(strings.Fields(raw), "")
			}
			head, tail, qualified = strings.Cut(raw, "::")
		}
		if m.decls[head] != "" {
			if p.Type() == "block" {
				return "" // a block-local item cannot name a crate export
			}
			if m.decls[head] == "mod_item" {
				return "self::" + raw
			}
			return raw
		}
		if p.Type() != "block" {
			break // a child module does not inherit its parent's imports
		}
	}
	return raw
}

// Only expression operands can read a constant. In particular a declaration,
// pattern, path component, field label, or macro token isn't a read.
func rustValueOperand(n *sitter.Node) bool {
	p := n.Parent()
	if p == nil {
		return false
	}
	switch p.Type() {
	case "let_declaration", "let_condition", "const_item", "static_item", "field_initializer", "match_arm":
		value := p.ChildByFieldName("value")
		return value != nil && value.Equal(n)
	case "block", "arguments", "shorthand_field_initializer", "base_field_initializer", "expression_statement",
		"array_expression", "tuple_expression", "binary_expression", "unary_expression", "return_expression",
		"parenthesized_expression", "reference_expression", "field_expression", "index_expression", "range_expression",
		"type_cast_expression", "assignment_expression", "compound_assignment_expr", "if_expression", "while_expression",
		"match_expression", "try_expression", "closure_expression", "array_type", "break_expression":
		return true
	}
	return false
}

// Return true when this spelling belongs to a value, so the static-access
// fallback cannot also resolve its last segment to an unrelated type.
func (v *rustValueUses) emit(n *sitter.Node, kind graph.EdgeKind, owner string, line int) bool {
	if n.Type() == "scoped_identifier" && !rustValueOperand(n) {
		return false
	}
	raw := n.Content(v.src)
	if kind == graph.EdgeInstantiates {
		raw, _, _ = strings.Cut(raw, "<")
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "::")
		if raw == "Self" {
			return true
		}
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		raw = strings.Join(strings.Fields(raw), "")
	}
	resolved := v.path(n, raw)
	if resolved == "" {
		return true
	}
	if kind == graph.EdgeReferences {
		// Bare reads need an explicit import. Same-file reads have their
		// own value-ref pass. A Type::MEMBER still names its receiver type.
		head, _, qualified := strings.Cut(resolved, "::")
		if !qualified || isRustCapitalized(head) || head == "std" || head == "core" || head == "alloc" {
			return false
		}
		if head != "" && isRustPrimitive(head) {
			return true // u32::MAX is neither a crate lookup nor a type named MAX
		}
		if !isRustCapitalized(rustLastPathSegment(resolved)) {
			return false
		}
		if n.Type() == "identifier" && rustCallHasLocalBinding(n, raw, v.src) {
			return true
		}
	}
	file := v.result.Nodes[0].FilePath
	if owner == file {
		if item := findEnclosingRustContainer(n, "const_item"); item != nil {
			if v.consts == nil {
				v.consts = make(map[rustVariantFunction]string)
				for _, decl := range v.result.Nodes {
					if decl.Kind == graph.KindConstant {
						v.consts[rustVariantFunction{name: decl.Name, start: decl.StartLine, end: decl.EndLine}] = decl.ID
					}
				}
			}
			if name := item.ChildByFieldName("name"); name != nil {
				key := rustVariantFunction{name: name.Content(v.src), start: int(item.StartPoint().Row) + 1, end: int(item.EndPoint().Row) + 1}
				if id := v.consts[key]; id != "" {
					owner = id
				}
			}
		}
	}
	key := owner + "\x00" + resolved + "\x00" + strconv.Itoa(line) + "\x00" + string(kind)
	if !v.seen[key] {
		v.seen[key] = true
		// Keep the spelling used at the site until binding. An imported alias
		// and its declaration can have different names; the path in Meta
		// carries the expanded import for the resolver.
		if resolved == raw {
			resolved = "" // use the path already in the unresolved target
		}
		v.result.Edges = append(v.result.Edges, &graph.Edge{
			From: owner, To: graph.UnresolvedMarker + raw, Kind: kind,
			FilePath: file, Line: line, Origin: graph.OriginASTResolved,
			Meta: map[string]any{"rust_value_path": resolved},
		})
	}
	return true
}
