package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// cppScopeAliases knows the other names a file gives to namespaces and types:
// `namespace fs = std::filesystem;`, `using Base = Widget<int>;` and typedefs.
// The namespaces that `using namespace` opens are under the empty name, and a
// template parameter T stands for `typename::T`, which no namespace or class is.
type cppScopeAliases map[string][]cppScopeAlias

// cppScopeAlias is one declaration, with the byte range it applies in.
type cppScopeAlias struct {
	target     []string
	start, end uint32
	inClass    bool
}

func (a cppScopeAliases) add(def *sitter.Node, src []byte) {
	name, target := def.ChildByFieldName("name"), def.ChildByFieldName("type")
	switch def.Type() {
	case "template_declaration":
		a.addTemplateParameters(def, src)
		return
	case "using_declaration":
		text := strings.TrimSuffix(strings.TrimSpace(def.Content(src)), ";")
		if words := strings.Fields(text); len(words) == 3 && words[1] == "namespace" {
			alias := cppAliasAt(def, strings.Split(words[2], "::"))
			alias.start = def.EndByte()
			a[""] = append(a[""], alias)
		}
		return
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
	text := name.Content(src)
	a[text] = append(a[text], cppAliasAt(def, scopes))
}

// cppAliasAt returns an alias that applies in the block def is in.
func cppAliasAt(def *sitter.Node, target []string) cppScopeAlias {
	alias := cppScopeAlias{target: target, end: ^uint32(0)}
	block := def.Parent()
	for block != nil && (block.Type() == "template_declaration" || strings.HasPrefix(block.Type(), "preproc_")) {
		block = block.Parent()
	}
	if block != nil {
		alias.start, alias.end = block.StartByte(), block.EndByte()
		alias.inClass = block.Type() == "field_declaration_list"
	}
	return alias
}

func (a cppScopeAliases) addTemplateParameters(def *sitter.Node, src []byte) {
	list := def.ChildByFieldName("parameters")
	if list == nil {
		return
	}
	for param := range list.NamedChildren() {
		name := param.ChildByFieldName("name")
		if count := int(param.NamedChildCount()); name == nil && count > 0 {
			name = param.NamedChild(count - 1)
		}
		if name != nil && name.Type() == "type_parameter_declaration" { // template <class> class T
			name = name.NamedChild(0)
		}
		if name == nil || name.Type() != "type_identifier" || param.Type() == "parameter_declaration" {
			continue
		}
		text := name.Content(src)
		a[text] = append(a[text], cppScopeAlias{
			target: []string{"typename", text}, start: def.StartByte(), end: def.EndByte(),
		})
	}
}

// opened returns the namespaces that `using namespace` opens at byte pos.
func (a cppScopeAliases) opened(pos uint32) []string {
	var out []string
	for _, using := range a[""] {
		if using.start <= pos && pos < using.end {
			out = append(out, strings.Join(a.expand(using.target, pos), "::"))
		}
	}
	return out
}

// cppAliasTarget returns the segments of the namespace or type that an alias
// names, or that a call has in front of its arguments.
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
		case "namespace_identifier", "type_identifier", "template_type", "identifier", "template_function":
			return append(scopes, cppScopeSegment(node, src))
		default:
			return nil
		}
	}
	return nil
}

// expand replaces an alias at the front of the scopes of a call at byte pos.
func (a cppScopeAliases) expand(scopes []string, pos uint32) []string {
	seen := map[string]bool{"": true} // ::b names no alias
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
// outside its class is not in the block of the class's aliases, so one that is
// declared once applies there too.
func (a cppScopeAliases) lookup(name string, pos uint32) []string {
	var best *cppScopeAlias
	for i, alias := range a[name] {
		if alias.start <= pos && pos < alias.end && (best == nil || alias.start >= best.start) {
			best = &a[name][i]
		}
	}
	if best == nil && len(a[name]) == 1 && a[name][0].inClass {
		best = &a[name][0]
	}
	if best == nil {
		return nil
	}
	return best.target
}
