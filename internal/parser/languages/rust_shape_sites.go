package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Look up a type from the inside out. Blocks inherit item bindings; a mod
// starts a new namespace. Only root aliases are in the resolver's import
// index, so expand nested imports here, without leaking them to siblings.
func (s rustVariantScopes) shapePath(n *sitter.Node, path string) string {
	head, _, qualified := strings.Cut(path, "::")
	if head == "Self" || head == "super" {
		return ""
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		scope := s.root
		module := true
		switch p.Type() {
		case "source_file":
		case "declaration_list", "block":
			scope = s.blockBindings(p)
			module = p.Type() == "declaration_list" && p.Parent().Type() == "mod_item"
		default:
			continue
		}
		if source, imported := scope.imports[head]; imported {
			if !scope.shapeSource(source) {
				return ""
			}
			if scope == s.root {
				return path
			}
			return strings.Join(strings.Fields(source), "") + path[len(head):]
		}
		if kind, declared := scope.decls[head]; declared {
			if !module || (!qualified && kind != "struct_item" && kind != "enum_item" && kind != "type_item") {
				return ""
			}
			// A local declaration also wins over file-level globs. Keep the
			// path proof separate from instantiation by an imported leaf name.
			if scope != s.root || (!qualified && len(scope.globs) != 0) {
				return "self::" + path
			}
			return path
		}
		if !qualified && len(scope.globs) != 0 {
			return scope.globShapePath(head)
		}
		if module {
			if qualified && scope.shapeSource(path) {
				return path
			}
			return ""
		}
	}
	return ""
}

func (m rustStdModule) shapeSource(path string) bool {
	if path == "" || strings.HasPrefix(path, "::") {
		return false
	}
	head, _, _ := strings.Cut(path, "::")
	switch strings.TrimSpace(head) {
	case "std", "core", "alloc":
		return m.decls[strings.TrimSpace(head)] == "mod_item"
	}
	return true
}

func (m rustStdModule) globShapePath(name string) string {
	// A glob alone is not evidence that a prelude name was shadowed.
	switch name {
	case "Some", "None", "Ok", "Err", "Option", "Result":
		return ""
	}
	// Keep workspace paths ahead of possible external preludes, in either
	// order. Different sources at the winning priority still compete.
	var source string
	var anchored, ambiguous bool
	for _, path := range m.globs {
		if !m.shapeSource(path) {
			continue
		}
		head, _, _ := strings.Cut(path, "::")
		local := head == "super" || head == "self" || head == "crate" || m.decls[head] == "mod_item"
		if source == "" || local && !anchored {
			source, anchored, ambiguous = path, local, false
		} else if local == anchored && source != path {
			ambiguous = true
		}
	}
	if source == "" || ambiguous {
		return ""
	}
	return source + "::" + name
}

// A literal and Shape::new() both produce EdgeInstantiates. Reuse that edge
// when the literal doesn't need a different, scope-qualified target.
type rustLiteralKey struct {
	owner string
	line  int
	name  string
}

func rustLiteralEdges(edges []*graph.Edge) map[rustLiteralKey]*graph.Edge {
	sites := make(map[rustLiteralKey]*graph.Edge)
	for _, e := range edges {
		if e.Kind != graph.EdgeInstantiates {
			continue
		}
		sites[rustLiteralKey{e.From, e.Line, rustLastPathSegment(graph.UnresolvedName(e.To))}] = e
	}
	return sites
}

// Record only syntax needed to distinguish a required field from one covered
// by ..base or a rest pattern. Never mistake a nested rest for the outer one.
func markRustShapeSite(e *graph.Edge, name *sitter.Node, src []byte) {
	site := name.Parent()
	if site == nil || site.HasError() {
		return
	}
	role, fields := "construction", site
	switch site.Type() {
	case "struct_expression":
		fields = site.ChildByFieldName("body")
	case "struct_pattern", "tuple_struct_pattern":
		role = "pattern"
	case "match_pattern", "let_condition":
		role, fields = "pattern", nil
	case "call_expression", "arguments", "return_expression", "let_declaration", "block", "match_arm", "field_initializer":
		fields = nil
	default:
		return
	}
	var rest bool
	var names strings.Builder
	if fields != nil {
		for c := range fields.NamedChildren() {
			var field *sitter.Node
			switch c.Type() {
			case "base_field_initializer", "remaining_field_pattern":
				rest = true
			case "field_initializer":
				field = c.ChildByFieldName("field")
			case "shorthand_field_initializer":
				field = c.NamedChild(int(c.NamedChildCount()) - 1)
			case "field_pattern":
				field = c.ChildByFieldName("name")
			}
			if field != nil {
				if names.Len() != 0 {
					names.WriteByte(' ')
				}
				names.WriteString(field.Content(src))
			}
		}
	}
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	// The graph coalesces same-owner, same-target references on one line.
	// Keep the two roles independent: a rest in one cannot cover the other.
	fieldsKey, restKey := "rust_fields", "rust_rest"
	if role == "pattern" {
		fieldsKey, restKey = "rust_pattern_fields", "rust_pattern_rest"
	}
	prior, _ := e.Meta["rust_site"].(string)
	if prior == "" {
		e.Meta["rust_site"] = role
	} else if prior != role {
		e.Meta["rust_site"] = "construction pattern"
	}
	// Within a role prefer an explicit use over one with a rest.
	if !strings.Contains(prior, role) || !rest {
		if rest {
			e.Meta[restKey] = true
		} else {
			delete(e.Meta, restKey)
		}
		if names.Len() != 0 {
			e.Meta[fieldsKey] = names.String()
		} else {
			delete(e.Meta, fieldsKey)
		}
	}
	if role == "pattern" {
		if line := rustClosedMatch(site); line != 0 {
			e.Meta["rust_match"] = strconv.Itoa(line)
		}
	}
}

// A new variant breaks a direct match consisting entirely of variant arms.
// Mark it once, on its first arm. Wildcards, bindings and nested or ambiguous
// patterns cannot establish that fact. In particular, if let isn't a match.
func rustClosedMatch(site *sitter.Node) int {
	if site.Type() != "match_pattern" {
		site = site.Parent()
	}
	if site == nil || site.Type() != "match_pattern" {
		return 0
	}
	arm := site.Parent()
	if arm == nil || arm.Type() != "match_arm" {
		return 0
	}
	block := arm.Parent()
	if block == nil || block.Type() != "match_block" || !block.NamedChild(0).Equal(arm) {
		return 0
	}
	for other := range block.NamedChildren() {
		if other.Type() != "match_arm" {
			continue
		}
		pat := other.ChildByFieldName("pattern")
		if pat == nil || pat.NamedChildCount() == 0 {
			return 0
		}
		n := pat.NamedChild(0)
		switch n.Type() {
		case "struct_pattern", "tuple_struct_pattern":
			n = n.ChildByFieldName("type")
		}
		if n == nil || (n.Type() != "scoped_identifier" && n.Type() != "scoped_type_identifier") {
			return 0
		}
	}
	return int(block.Parent().StartPoint().Row) + 1
}

// Self in a direct impl method denotes the implementing type. A nested
// item has its own scope and cannot inherit that binding.
func rustShapeSelf(n *sitter.Node, src []byte) string {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Type() != "function_item" {
			continue
		}
		list := p.Parent()
		if list == nil || list.Type() != "declaration_list" {
			return ""
		}
		if impl := list.Parent(); impl != nil && impl.Type() == "impl_item" {
			typ := impl.ChildByFieldName("type")
			if typ != nil && typ.Type() == "generic_type" {
				typ = typ.ChildByFieldName("type")
			}
			if typ != nil {
				return typ.Content(src)
			}
		}
		return ""
	}
	return ""
}
