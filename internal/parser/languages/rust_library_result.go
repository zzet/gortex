package languages

import (
	"bytes"
	"strings"
	"unicode"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

const rustLibraryResultVia = "rust_library_result"

type rustLibraryResultSite struct {
	owner, factory string
	lexical        bool
}

// The immediately preceding statement must bind this receiver to the
// unwrapped constructor. Do not invent a function-wide type for it: loops,
// patterns and nested blocks can shadow it.
func rustLibraryResultReceiver(recv *sitter.Node, src []byte) rustLibraryResultSite {
	if recv == nil || recv.Type() != "identifier" {
		return rustLibraryResultSite{}
	}
	stmt, block := recv, recv.Parent()
	for ; block != nil && block.Type() != "block"; stmt, block = block, block.Parent() {
		switch block.Type() {
		case "closure_expression", "match_arm", "let_condition":
			return rustLibraryResultSite{}
		}
	}
	if block == nil {
		return rustLibraryResultSite{}
	}
	prev := stmt.PrevNamedSibling()
	for prev != nil && (prev.Type() == "line_comment" || prev.Type() == "block_comment") {
		prev = prev.PrevNamedSibling()
	}
	if prev == nil || prev.Type() != "let_declaration" {
		return rustLibraryResultSite{}
	}
	pat, rhs := prev.ChildByFieldName("pattern"), prev.ChildByFieldName("value")
	if pat == nil || pat.Type() != "identifier" || pat.Content(src) != recv.Content(src) || rhs == nil || rhs.Type() != "call_expression" {
		return rustLibraryResultSite{}
	}
	selector := rhs.ChildByFieldName("function")
	if selector == nil || selector.Type() != "field_expression" {
		return rustLibraryResultSite{}
	}
	unwrap, inner := selector.ChildByFieldName("field"), selector.ChildByFieldName("value")
	if unwrap == nil || (unwrap.Content(src) != "unwrap" && unwrap.Content(src) != "expect") || inner == nil || inner.Type() != "call_expression" {
		return rustLibraryResultSite{}
	}
	callee := inner.ChildByFieldName("function")
	if callee == nil || callee.Type() != "scoped_identifier" {
		return rustLibraryResultSite{}
	}
	owner, method := callee.ChildByFieldName("path"), callee.ChildByFieldName("name")
	if owner == nil || method == nil || owner.Type() != "identifier" || method.Type() != "identifier" {
		return rustLibraryResultSite{}
	}
	site := rustLibraryResultSite{owner: owner.Content(src), factory: method.Content(src)}
	if prev.ChildByFieldName("type") != nil || len(rustCollectAttributes(prev)) != 0 {
		return site
	}
	for c := range prev.NamedChildren() {
		if c.Type() == "mutable_specifier" {
			return site
		}
	}
	fn := findEnclosingRustContainer(block, "function_item")
	if fn == nil || fn.Parent() == nil || fn.Parent().Type() != "source_file" || fn.ChildByFieldName("type_parameters") != nil {
		return site
	}
	for scope := block; scope != nil && scope.Type() != "source_file"; scope = scope.Parent() {
		if scope.Type() == "block" && rustLibraryScopeBinds(scope, site.owner, false, src) {
			return site
		}
	}
	root := fn.Parent()
	var imported bool
	for item := range root.NamedChildren() {
		if item.Type() == "use_declaration" {
			if arg := item.ChildByFieldName("argument"); arg != nil && rustLibraryHasWord(arg.Content(src), site.owner) {
				imported = true
			}
		}
	}
	if !imported {
		return rustLibraryResultSite{} // leave same-file construction to local inference
	}
	site.lexical = !rustLibraryScopeBinds(root, site.owner, true, src)
	return site
}

// At file scope the resolver will check the explicit import. Globs can
// introduce a competing name, as can local items and named block imports.
func rustLibraryScopeBinds(scope *sitter.Node, name string, allowNamedUse bool, src []byte) bool {
	for item := range scope.NamedChildren() {
		if item.Type() == "use_declaration" {
			arg := item.ChildByFieldName("argument")
			if arg == nil || strings.Contains(arg.Content(src), "*") || (!allowNamedUse && rustLibraryHasWord(arg.Content(src), name)) {
				return true
			}
			continue
		}
		for _, key := range []string{"name", "alias"} {
			if id := item.ChildByFieldName(key); id != nil && id.Content(src) == name {
				return true
			}
		}
	}
	return false
}

func rustLibraryHasWord(source, name string) bool {
	for _, word := range strings.FieldsFunc(source, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if word == name {
			return true
		}
	}
	return false
}

func rustLibraryResultStamp(meta map[string]any, fn *sitter.Node, owner string, src []byte) {
	impl := fn.Parent().Parent()
	root := impl.Parent()
	if root == nil || root.Type() != "source_file" || !rustLibraryImplAttributes(impl, src) || len(rustCollectAttributes(fn)) != 0 ||
		impl.ChildByFieldName("type_parameters") != nil || fn.ChildByFieldName("type_parameters") != nil {
		return
	}
	typ := impl.ChildByFieldName("type")
	if typ == nil || typ.Type() != "type_identifier" || typ.Content(src) != owner {
		return
	}
	inherent := impl.ChildByFieldName("trait") == nil
	params := fn.ChildByFieldName("parameters")
	if params == nil {
		return
	}
	for p := range params.NamedChildren() {
		if p.Type() != "self_parameter" {
			continue
		}
		if strings.Join(strings.Fields(p.Content(src)), "") == "&self" {
			meta["rust_library_shared_self"] = true
			if inherent && rustVisibility(fn, src) == VisibilityPublic {
				meta["rust_library_inherent_method"] = true
			}
		}
		return
	}
	if !inherent || rustVisibility(fn, src) != VisibilityPublic || meta["is_async"] == true {
		return
	}
	ret := fn.ChildByFieldName("return_type")
	if ret == nil || ret.Type() != "generic_type" || ret.NamedChildCount() != 2 {
		return
	}
	head, args := ret.NamedChild(0), ret.NamedChild(1)
	if args.Type() != "type_arguments" || args.NamedChildCount() != 2 || args.NamedChild(0).Content(src) != "Self" {
		return
	}
	switch head.Content(src) {
	case "Result":
		if bytes.Contains(src, []byte("no_implicit_prelude")) || rustLibraryScopeBinds(root, "Result", false, src) {
			return
		}
	case "::std::result::Result", "::core::result::Result":
	case "std::result::Result", "core::result::Result":
		if rustLibraryScopeBinds(root, strings.Split(head.Content(src), "::")[0], false, src) {
			return
		}
	default:
		return
	}
	meta["rust_library_result_self"] = true
}

func rustLibraryDefaultModules(root *sitter.Node, src []byte) string {
	var names []string
	counts := map[string]int{}
	for item := range root.NamedChildren() {
		if item.Type() != "mod_item" {
			continue
		}
		if id := item.ChildByFieldName("name"); id != nil {
			name := id.Content(src)
			counts[name]++
			if item.ChildByFieldName("body") == nil && len(rustCollectAttributes(item)) == 0 {
				names = append(names, name)
			}
		}
	}
	var modules []string
	for _, name := range names {
		if counts[name] == 1 {
			modules = append(modules, name)
		}
	}
	return strings.Join(modules, " ")
}

func rustLibraryResultTestFile(file string) bool {
	_, tail, ok := strings.Cut("/"+file, "/tests/")
	return ok && !strings.Contains(tail, "/")
}

// async_trait preserves the source's shared receiver. Other impl attributes
// can change the available methods; those are not part of this proof.
func rustLibraryImplAttributes(impl *sitter.Node, src []byte) bool {
	for _, attr := range rustCollectAttributes(impl) {
		if strings.Join(strings.Fields(attr.Content(src)), "") != "#[async_trait]" {
			return false
		}
	}
	return true
}
