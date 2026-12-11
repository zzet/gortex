package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

const rustLibraryResultVia = "rust_library_result"

type rustLibraryResultSite struct {
	owner, factory string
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
		return rustLibraryResultSite{}
	}
	for c := range prev.NamedChildren() {
		if c.Type() == "mutable_specifier" {
			return rustLibraryResultSite{}
		}
	}
	fn := findEnclosingRustContainer(block, "function_item")
	if fn == nil || fn.Parent() == nil || fn.Parent().Type() != "source_file" || fn.ChildByFieldName("type_parameters") != nil {
		return rustLibraryResultSite{}
	}
	for scope := block; scope != nil && scope.Type() != "source_file"; scope = scope.Parent() {
		if scope.Type() == "block" && rustScopeMayBind(scope, site.owner, src) {
			return rustLibraryResultSite{}
		}
	}
	root := fn.Parent()
	var imported bool
	for item := range root.NamedChildren() {
		if item.Type() == "use_declaration" {
			if arg := item.ChildByFieldName("argument"); arg != nil && containsRustIdentifier(arg.Content(src), site.owner) {
				imported = true
			}
		}
	}
	if !imported {
		return rustLibraryResultSite{} // leave same-file construction to local inference
	}
	if rustScopeMayBindWithNamedUses(root, site.owner, src, false) {
		return rustLibraryResultSite{}
	}
	return site
}

func rustLibraryResultStamp(meta map[string]any, fn *sitter.Node, owner string, src []byte) {
	impl := fn.Parent().Parent()
	if impl.ChildByFieldName("trait") != nil {
		rustLibraryStampValueSelf(meta, fn, src)
	}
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
	if rustReturnsStandardSelfResult(fn, root, src) {
		meta["rust_library_result_self"] = true
	}
}

// A by-value trait receiver can match before an inherent shared receiver.
// Retain the evidence even for nested impls and trait-provided defaults.
func rustLibraryStampValueSelf(meta map[string]any, fn *sitter.Node, src []byte) {
	params := fn.ChildByFieldName("parameters")
	if params == nil {
		return
	}
	for param := range params.NamedChildren() {
		switch param.Type() {
		case "self_parameter":
			if !strings.HasPrefix(strings.TrimSpace(param.Content(src)), "&") {
				meta["rust_library_by_value_self"] = true
			}
			return
		case "parameter":
			pat, typ := param.ChildByFieldName("pattern"), param.ChildByFieldName("type")
			if pat != nil && pat.Content(src) == "self" && typ != nil && typ.Type() != "reference_type" {
				meta["rust_library_by_value_self"] = true
			}
		}
	}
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
	file = "/" + file
	if strings.Contains(file, "/src/") {
		return false
	}
	_, tail, ok := strings.Cut(file, "/tests/")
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
