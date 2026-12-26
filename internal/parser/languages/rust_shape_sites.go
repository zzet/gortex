package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// A bare type needs a declaration or explicit import. This excludes prelude
// constructors without reserving their names. Inspect import origins only
// to filter standard paths; the resolver needs the original alias spelling.
func (m rustStdModule) shapeCandidate(head string, qualified bool) bool {
	if path, imported := m.imports[head]; imported {
		if path == "" {
			return false // ambiguous import
		}
		head, _, _ = strings.Cut(strings.TrimPrefix(path, "::"), "::")
		head = strings.TrimSpace(head)
	} else if !qualified {
		switch m.decls[head] {
		case "struct_item", "enum_item", "type_item":
			return true
		}
		return false
	}
	switch head {
	case "std", "core", "alloc":
		return m.decls[head] == "mod_item"
	}
	return true
}

// A literal and Shape::new() both produce EdgeInstantiates. Attach syntax to
// the existing edge without creating a second reference to the same site.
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
	// The graph coalesces same-owner, same-target uses on one line. An
	// explicit use still needs updating even if another use has a rest.
	if prior := e.Meta["rust_site"]; prior == nil || !rest {
		if prior != nil {
			delete(e.Meta, "rust_rest")
			delete(e.Meta, "rust_fields")
		}
		e.Meta["rust_site"] = role
		if rest {
			e.Meta["rust_rest"] = true
		}
		if names.Len() != 0 {
			e.Meta["rust_fields"] = names.String()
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
