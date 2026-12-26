package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// cppScopeAliases knows the other names a file gives to namespaces and types:
// `namespace fs = std::filesystem;`, `using Base = Widget<int>;` and typedefs.
type cppScopeAliases map[string][]cppScopeAlias

// cppScopeAlias is one declaration, with the byte range of the block it is in.
type cppScopeAlias struct {
	target     []string
	start, end uint32
}

func (a cppScopeAliases) add(def *sitter.Node, src []byte) {
	name, target := def.ChildByFieldName("name"), def.ChildByFieldName("type")
	switch def.Type() {
	case "namespace_alias_definition":
		target = def.NamedChild(int(def.NamedChildCount()) - 1)
	case "type_definition":
		name = def.ChildByFieldName("declarator")
		if name != nil && name.Type() != "type_identifier" {
			return // a pointer, an array or a function
		}
	}
	scopes := cppAliasTarget(target, src)
	if name == nil || len(scopes) == 0 {
		return
	}
	alias := cppScopeAlias{target: scopes, end: ^uint32(0)}
	if block := def.Parent(); block != nil {
		alias.start, alias.end = block.StartByte(), block.EndByte()
	}
	text := name.Content(src)
	a[text] = append(a[text], alias)
}

// cppAliasTarget returns the segments of the namespace or type an alias names.
func cppAliasTarget(node *sitter.Node, src []byte) []string {
	var scopes []string
	for node != nil {
		switch node.Type() {
		case "type_descriptor":
			if node.ChildByFieldName("declarator") != nil {
				return nil
			}
			node = node.ChildByFieldName("type")
		case "struct_specifier", "class_specifier":
			node = node.ChildByFieldName("name")
		case "qualified_identifier":
			if scope := node.ChildByFieldName("scope"); scope != nil {
				scopes = append(scopes, cppScopeSegment(scope, src))
			}
			node = node.ChildByFieldName("name")
		case "nested_namespace_specifier":
			for part := range strings.SplitSeq(node.Content(src), "::") {
				scopes = append(scopes, strings.TrimSpace(part))
			}
			return scopes
		case "namespace_identifier", "type_identifier", "template_type":
			return append(scopes, cppScopeSegment(node, src))
		default:
			return nil
		}
	}
	return nil
}

// expand replaces an alias at the front of the scopes of a call at byte pos.
func (a cppScopeAliases) expand(scopes []string, pos uint32) []string {
	seen := map[string]bool{}
	for !seen[scopes[0]] {
		seen[scopes[0]] = true
		target := a.lookup(scopes[0], pos)
		if target == nil {
			break
		}
		scopes = append(append([]string{}, target...), scopes[1:]...)
	}
	return scopes
}

// lookup returns the target of the innermost alias around pos. A method defined
// outside its class is not in the block of the class's aliases, so an alias
// declared once applies everywhere.
func (a cppScopeAliases) lookup(name string, pos uint32) []string {
	var best *cppScopeAlias
	for i, alias := range a[name] {
		if alias.start <= pos && pos < alias.end && (best == nil || alias.start >= best.start) {
			best = &a[name][i]
		}
	}
	if best == nil && len(a[name]) == 1 {
		best = &a[name][0]
	}
	if best == nil {
		return nil
	}
	return best.target
}
