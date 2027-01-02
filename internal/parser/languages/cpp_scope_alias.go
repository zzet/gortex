package languages

import (
	"bytes"
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// cppScopeAliases knows the other names a file gives to namespaces and types:
// `namespace fs = std::filesystem;`, `using Base = Widget<int>;` and typedefs.
// The namespaces that `using namespace` opens are under the empty name, and a
// template parameter T stands for `typename::T`, which no namespace or class is.
type cppScopeAliases struct {
	names  map[string][]cppScopeAlias
	types  map[string][]cppScopeAlias // classes, which hide an alias further out
	blocks map[string][]cppScopeBlock // by namespace
	seen   map[string]bool            // what declares found

	templates map[string]bool // classes declared as a template
}

// cppScopeAlias is one declaration, with the byte range it applies in. One in a
// namespace applies in the later blocks of that namespace as well.
type cppScopeAlias struct {
	target     []string
	start, end uint32
	at         uint32 // where it is written
	inClass    bool
	inFile     bool // outside of classes, functions and templates
	namespace  string
}

type cppScopeBlock struct{ start, end uint32 }

func newCppScopeAliases() cppScopeAliases {
	return cppScopeAliases{
		names:  map[string][]cppScopeAlias{},
		types:  map[string][]cppScopeAlias{},
		blocks: map[string][]cppScopeBlock{},
		seen:   map[string]bool{},

		templates: map[string]bool{},
	}
}

func (a cppScopeAliases) add(def *sitter.Node, src []byte) {
	name, target := def.ChildByFieldName("name"), def.ChildByFieldName("type")
	switch def.Type() {
	case "template_declaration":
		a.addTemplateParameters(def, src)
		for child := range def.NamedChildren() {
			if name := child.ChildByFieldName("name"); name != nil && (child.Type() == "class_specifier" || child.Type() == "struct_specifier") {
				a.templates[name.Content(src)] = true
			}
		}
		return
	case "namespace_definition":
		a.addNamespace(def, src)
		return
	case "using_declaration":
		text := strings.TrimSuffix(strings.TrimSpace(def.Content(src)), ";")
		if words := strings.Fields(text); len(words) == 3 && words[1] == "namespace" {
			alias := cppAliasAt(def, strings.Split(words[2], "::"), src)
			alias.start = def.EndByte()
			a.names[""] = append(a.names[""], alias)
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
	a.names[text] = append(a.names[text], cppAliasAt(def, scopes, src))
}

// ofFile returns the other names for types that apply in the files that include this one, as
// `fmt::format_args=basic_format_args`, with the namespace in front. The ones in a class are in
// stampCppTypeAliases.
func (a cppScopeAliases) ofFile() []string {
	var found []string
	for name, aliases := range a.names {
		if name == "" {
			continue
		}
		for _, alias := range aliases {
			if !alias.inFile {
				continue
			}
			if target, _ := a.visible(alias.target[0], alias.at); len(target) > 0 && target[0] == "typename" ||
				len(alias.target) == 1 && (isCppPrimitive(alias.target[0]) || alias.target[0] == name) {
				continue
			}
			found = append(found, cppJoinNamespace(alias.namespace, []string{name})+"="+strings.Join(alias.target, "::"))
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

func (a cppScopeAliases) addType(name string, def *sitter.Node, src []byte) {
	if def.ChildByFieldName("body") != nil || cppStandaloneSpecifier(def) {
		a.types[name] = append(a.types[name], cppAliasAt(def, nil, src))
	}
}

// addNamespace records the block of a namespace. That of a::b is one of a too,
// and starts earlier as such, so that a name in a::b comes first.
func (a cppScopeAliases) addNamespace(def *sitter.Node, src []byte) {
	if cppNamespaceIsOpen(def, src) {
		return
	}
	name := def.ChildByFieldName("name")
	_, path := enclosingCppNamespace(def, src)
	start := name.StartByte()
	for part := range strings.SplitSeq(name.Content(src), "::") {
		if own := strings.TrimSpace(part); !strings.HasPrefix(own, "inline ") {
			path = cppJoinNamespace(path, []string{own})
			a.blocks[path] = append(a.blocks[path], cppScopeBlock{start: start, end: def.EndByte()})
		}
		start += uint32(len(part) + len("::"))
	}
}

// cppNamespaceIsOpen reports whether the names in a namespace are also names in
// the block around it, as in an unnamed or inline one.
func cppNamespaceIsOpen(def *sitter.Node, src []byte) bool {
	return def.ChildByFieldName("name") == nil || bytes.HasPrefix(src[def.StartByte():def.EndByte()], []byte("inline"))
}

// cppAliasAt returns an alias that applies in the block def is in.
func cppAliasAt(def *sitter.Node, target []string, src []byte) cppScopeAlias {
	alias := cppScopeAlias{target: target, at: def.StartByte(), end: ^uint32(0), inFile: true}
	block := def.Parent()
	for block != nil && cppBlockIsOpen(block, src) {
		block = block.Parent()
	}
	if block != nil {
		alias.start, alias.end = block.StartByte(), block.EndByte()
		alias.inClass = block.Type() == "field_declaration_list"
		alias.inFile = block.Type() == "namespace_definition" || block.Type() == "translation_unit"
		if block.Type() == "namespace_definition" {
			_, alias.namespace = enclosingCppNamespace(def, src)
		}
	}
	return alias
}

// cppBlockIsOpen reports whether a name declared in node applies around it too.
func cppBlockIsOpen(node *sitter.Node, src []byte) bool {
	switch kind := node.Type(); kind {
	case "template_declaration", "linkage_specification", "declaration_list":
		return true // the list is the body of a namespace or of extern "C"
	case "namespace_definition":
		return cppNamespaceIsOpen(node, src)
	default:
		return strings.HasPrefix(kind, "preproc_")
	}
}

// from returns where the block around pos that alias applies in starts.
func (a cppScopeAliases) from(alias cppScopeAlias, pos uint32) (uint32, bool) {
	start, found := alias.start, alias.start <= pos && pos < alias.end
	for _, block := range a.blocks[alias.namespace] {
		if alias.start <= block.start && block.start <= pos && pos < block.end {
			start, found = block.start, true
		}
	}
	return start, found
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
		a.names[text] = append(a.names[text], cppScopeAlias{
			target: []string{"typename", text}, start: def.StartByte(), end: def.EndByte(),
		})
	}
}

// opened returns the namespaces that `using namespace` opens at byte pos.
func (a cppScopeAliases) opened(pos uint32) []string {
	var out []string
	for _, using := range a.names[""] {
		if _, found := a.from(using, pos); found {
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

// meansNoFunction reports whether a name stands behind std or a scope that this file
// doesn't declare, as in `std::chrono::duration_cast`: that can't mean a function of
// the file, whose name may be the same.
func (a cppScopeAliases) meansNoFunction(n *sitter.Node, src []byte, nodes []*graph.Node) bool {
	scope := ""
	for up := n.Parent(); up != nil; n, up = up, up.Parent() {
		if up.Type() == "template_function" {
			continue
		}
		name, outer := up.ChildByFieldName("name"), up.ChildByFieldName("scope")
		if up.Type() != "qualified_identifier" || name == nil || !name.Equal(n) {
			break
		}
		if outer == nil {
			continue // the front of ::std::get
		}
		// A file opens std only to add to what others declare there.
		if outer.Content(src) == "std" {
			return true
		}
		if scope == "" {
			scope = cppScopeSegment(outer, src)
		}
	}
	return scope != "" && !a.declares(scope, src, nodes)
}

// declares reports whether the file has a namespace or a type of that name, another
// name for one, or a function defined as a member of it. It also looks at the text,
// as macros can keep the parser from seeing a namespace.
func (a cppScopeAliases) declares(scope string, src []byte, nodes []*graph.Node) bool {
	if len(a.names[scope]) > 0 || len(a.types[scope]) > 0 {
		return true
	}
	declared, known := a.seen[scope]
	if !known {
		declared = slices.ContainsFunc(nodes, func(n *graph.Node) bool {
			owner, _ := n.Meta["receiver"].(string)
			return owner == scope
		}) || regexp.MustCompile(`\b(namespace|class|struct|union)\b[^;{}()]*\b`+regexp.QuoteMeta(scope)+`\b`).Match(src)
		a.seen[scope] = declared
	}
	return declared
}

// expand replaces an alias at the front of the scopes of a call at byte pos.
func (a cppScopeAliases) expand(scopes []string, pos uint32) []string {
	return cppExpandScopes(scopes, func(name string) []string { return a.lookup(name, pos) })
}

// expandType is expand for a type that is written at pos itself, where an alias of some other class
// says nothing. A template parameter stays as it is.
func (a cppScopeAliases) expandType(scopes []string, pos uint32) []string {
	expanded := cppExpandScopes(scopes, func(name string) []string {
		target, _ := a.visible(name, pos)
		return target
	})
	if expanded[0] == "typename" {
		return scopes
	}
	return expanded
}

func cppExpandScopes(scopes []string, lookup func(name string) []string) []string {
	seen := map[string]bool{"": true} // ::b names no alias
	for !seen[scopes[0]] {
		seen[scopes[0]] = true
		target := lookup(scopes[0])
		if target == nil {
			break
		}
		scopes = append(append([]string{}, target...), scopes[1:]...)
	}
	return scopes
}

// lookup returns the target of the innermost alias around pos, unless a class
// further in has the same name. That goes for code in front of the class too,
// where C++ still finds the alias. A method defined outside its class is not in the
// block of the class's aliases, so one that is declared once applies there too.
func (a cppScopeAliases) lookup(name string, pos uint32) []string {
	target, hidden := a.visible(name, pos)
	if named := a.names[name]; target == nil && !hidden && len(named) == 1 && named[0].inClass {
		return named[0].target
	}
	return target
}

// visible is lookup for the blocks around pos alone. hidden reports that a class hides the alias.
func (a cppScopeAliases) visible(name string, pos uint32) (target []string, hidden bool) {
	var best uint32
	for _, alias := range a.names[name] {
		if start, found := a.from(alias, pos); found && (target == nil || start >= best) {
			target, best = alias.target, start
		}
	}
	if target == nil {
		return nil, false
	}
	for _, class := range a.types[name] {
		if start, found := a.from(class, pos); found && start > best {
			return nil, true
		}
	}
	return target, false
}
