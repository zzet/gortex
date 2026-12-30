package languages

import (
	"bytes"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// rustStdModule tracks imports and declarations for bounded, same-module
// edges where an external library's call is not represented in the graph.
// A duplicate declaration/import is ambiguous and never grants a link.
type rustStdModule struct {
	src        []byte
	imports    map[string]string
	globs      []string
	decls      map[string]string
	funcs      map[string]*sitter.Node
	impls      map[string]string
	readLimits map[string]bool
}

// Both shape sites and standard-library dispatch need the root bindings
// before visiting expressions: a use or item can follow its first use.
func collectRustStdModule(root *sitter.Node, ranges []funcRange, src []byte) rustStdModule {
	m := rustStdModule{src: src, imports: map[string]string{}, decls: map[string]string{}, funcs: map[string]*sitter.Node{}, impls: map[string]string{}}
	var implementations []*sitter.Node
	for n := range root.NamedChildren() {
		switch n.Type() {
		case "use_declaration":
			m.addUse(n.ChildByFieldName("argument"), "")
		case "impl_item":
			implementations = append(implementations, n)
		default:
			name := m.text(n.ChildByFieldName("name"))
			if name != "" {
				if _, ok := m.decls[name]; ok {
					m.decls[name] = ""
					delete(m.funcs, name)
				} else {
					m.decls[name] = n.Type()
					if n.Type() == "function_item" {
						m.funcs[name] = n
					}
				}
			}
		}
	}
	for _, n := range implementations {
		typ := m.text(n.ChildByFieldName("type"))
		trait := m.canonical(m.text(n.ChildByFieldName("trait")))
		body := n.ChildByFieldName("body")
		if !isRustCapitalized(typ) || (m.decls[typ] != "struct_item" && m.decls[typ] != "enum_item") || body == nil {
			continue
		}
		var method string
		switch trait {
		case "std::fmt::Display", "core::fmt::Display":
			trait, method = "Display", "fmt"
		case "std::io::Read":
			trait, method = "Read", "read"
		default:
			continue
		}
		for f := range body.NamedChildren() {
			if f.Type() == "function_item" && m.text(f.ChildByFieldName("name")) == method {
				id := findEnclosingFunc(ranges, int(f.StartPoint().Row)+1)
				if id != "" {
					key := trait + "::" + typ
					if _, exists := m.impls[key]; exists {
						id = ""
					}
					m.impls[key] = id
				}
			}
		}
	}
	return m
}

func emitRustStdCalls(root *sitter.Node, ranges []funcRange, file string, m rustStdModule, result *parser.ExtractionResult) {
	var hasDisplay, hasRead bool
	for key, id := range m.impls {
		if id != "" {
			hasDisplay = hasDisplay || strings.HasPrefix(key, "Display::")
			hasRead = hasRead || strings.HasPrefix(key, "Read::")
		}
	}
	if !hasDisplay && !hasRead {
		return
	}
	emit := func(n *sitter.Node, to, via string) {
		line := int(n.StartPoint().Row) + 1
		from := findEnclosingFunc(ranges, line)
		if from != "" && from != to && to != "" {
			result.Edges = append(result.Edges, &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: line,
				Origin: graph.OriginASTInferred, Meta: map[string]any{"rust_dispatch": via}})
		}
	}
	// The capture pass walks every function; it can only match log::warn.
	if hasDisplay && bytes.Contains(m.src, []byte("warn")) {
		m.emitCapturedDisplay(root, emit)
	}
	if hasRead {
		m.readLimits = m.positiveReadLimits(root)
		m.emitReadDelegation(emit)
	}
}

func (m rustStdModule) text(n *sitter.Node) string {
	if n == nil {
		return ""
	}
	return strings.TrimSpace(n.Content(m.src))
}

func (m *rustStdModule) addUse(n *sitter.Node, prefix string) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "scoped_use_list":
		if path := m.text(n.ChildByFieldName("path")); path != "" {
			prefix += path + "::"
		}
		m.addUse(n.ChildByFieldName("list"), prefix)
	case "use_list":
		for child := range n.NamedChildren() {
			m.addUse(child, prefix)
		}
	case "use_wildcard":
		// A wildcard shadows standard-library lookups but does not bind
		// any particular name. Retain its module for scoped shape lookup.
		m.imports[""] = ""
		path := strings.Join(strings.Fields(prefix+m.text(n)), "")
		m.globs = append(m.globs, strings.TrimSuffix(path, "::*"))
	default:
		str := m.text(n)
		local := rustLastPathSegment(str)
		if n.Type() == "use_as_clause" {
			str, local = m.text(n.ChildByFieldName("path")), m.text(n.ChildByFieldName("alias"))
		} else if str == "self" {
			str, local = "", rustLastPathSegment(strings.TrimSuffix(prefix, "::"))
		}
		canonical := strings.TrimSuffix(prefix+str, "::")
		if old, exists := m.imports[local]; exists && old != canonical {
			canonical = ""
		}
		m.imports[local] = canonical
	}
}

func (m rustStdModule) canonical(path string) string {
	path = strings.Join(strings.Fields(path), "")
	absolute := strings.HasPrefix(path, "::")
	path = strings.TrimPrefix(path, "::")
	if absolute {
		return path
	}
	head, tail, qualified := strings.Cut(path, "::")
	if _, shadow := m.decls[head]; shadow {
		return ""
	}
	if resolved, exists := m.imports[head]; exists {
		if resolved == "" {
			return ""
		}
		if qualified {
			return resolved + "::" + tail
		}
		return resolved
	}
	return path
}

// The function item must be uniquely declared in this module and not hidden
// by a parameter, let binding or nested item named the same in this body.
func (m rustStdModule) localCall(n *sitter.Node, shadow map[string]bool) *sitter.Node {
	if n == nil || n.Type() != "call_expression" {
		return nil
	}
	fn := n.ChildByFieldName("function")
	if fn == nil || fn.Type() != "identifier" {
		return nil
	}
	name := m.text(fn)
	if shadow[""] || shadow[name] {
		return nil
	}
	return m.funcs[name]
}

func (m rustStdModule) fnShadow(fn *sitter.Node) map[string]bool {
	names := map[string]bool{}
	walkRustNodes(fn, func(n *sitter.Node) bool {
		switch n.Type() {
		case "parameter", "let_declaration", "let_condition", "for_expression", "match_arm":
			m.markPattern(names, n.ChildByFieldName("pattern"))
		case "use_declaration":
			local := rustStdModule{src: m.src, imports: map[string]string{}}
			local.addUse(n.ChildByFieldName("argument"), "")
			for name := range local.imports {
				names[name] = true
			}
			return false
		case "macro_definition", "mod_item", "struct_item", "type_item", "enum_item", "const_item", "static_item", "const_parameter":
			names[m.text(n.ChildByFieldName("name"))] = true
			return false
		case "function_item":
			if !n.Equal(fn) {
				names[m.text(n.ChildByFieldName("name"))] = true
				return false
			}
		case "closure_expression", "macro_invocation":
			return false
		}
		return true
	})
	return names
}

func (m rustStdModule) markPattern(names map[string]bool, pattern *sitter.Node) {
	walkRustNodes(pattern, func(n *sitter.Node) bool {
		switch n.Type() {
		case "tuple_struct_pattern", "struct_pattern":
			typ := n.ChildByFieldName("type")
			for child := range n.NamedChildren() {
				if typ == nil || !child.Equal(typ) {
					m.markPattern(names, child)
				}
			}
			return false
		case "scoped_identifier", "scoped_type_identifier":
			return false
		}
		if n.Type() == "identifier" || n.Type() == "shorthand_field_identifier" {
			names[m.text(n)] = true
		}
		return true
	})
}
