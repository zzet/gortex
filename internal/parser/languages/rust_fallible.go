package languages

import (
	"bytes"
	"strings"
	"unicode"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// rustFallibleLocals records proven unwrapped constructor types only for the
// enclosing function. A second binding of the same name makes this inference
// ambiguous; the native extractor does not track statement-order shadowing.
func rustFallibleLocals(lets []rustDeferredLet, defs []rustFuncDef, ranges []funcRange, src []byte) map[string]map[string]string {
	var locals map[string]map[string]string
	for _, binding := range lets {
		if binding.value == nil || binding.typeRaw != "" {
			continue
		}
		owner := rustUnwrappedConstructor(binding.value, defs, src)
		if owner == "" {
			continue
		}
		caller := findEnclosingFunc(ranges, binding.line)
		if caller == "" {
			continue
		}
		if rustFallibleBindingMayBeShadowed(binding.value, binding.name, src) {
			continue
		}
		if locals == nil {
			locals = make(map[string]map[string]string)
		}
		if locals[caller] == nil {
			locals[caller] = make(map[string]string)
		}
		locals[caller][binding.name] = owner
	}
	return locals
}

// The let query only recognises simple identifiers. A tuple, match arm,
// for binding, or closure parameter can still shadow that identifier. Refuse
// the hint for the whole function rather than guessing which use is in scope.
func rustFallibleBindingMayBeShadowed(value *sitter.Node, name string, src []byte) bool {
	fn := findEnclosingRustContainer(value, "function_item")
	if fn == nil || value.Parent() == nil {
		return true
	}
	original := value.Parent()
	shadowed := false
	walkRustNodes(fn, func(n *sitter.Node) bool {
		if shadowed || (n.Type() == "function_item" && !n.Equal(fn)) {
			return false
		}
		var pattern *sitter.Node
		switch n.Type() {
		case "parameter", "let_declaration", "let_condition", "for_expression", "match_arm":
			if !n.Equal(original) {
				pattern = n.ChildByFieldName("pattern")
			}
		case "closure_parameters":
			pattern = n
		case "static_item", "const_item":
			// A block item is visible throughout its block.
			pattern = n.ChildByFieldName("name")
		case "macro_invocation":
			// A macro can bind an identifier passed to it.
			if !rustNonBindingMacro(n, src) {
				pattern = n
			}
		}
		shadowed = pattern != nil && containsRustIdentifier(pattern.Content(src), name)
		return !shadowed
	})
	return shadowed
}

// rustUnwrappedConstructor recognizes Type::method(...).expect(...) (or
// .unwrap()) when there is one same-file inherent signature returning the
// standard Result<Self, E>. Type and Result name resolution is deliberately
// limited to local declarations, the prelude, and simple parent imports.
func rustUnwrappedConstructor(expr *sitter.Node, defs []rustFuncDef, src []byte) string {
	if expr.Type() != "call_expression" {
		return ""
	}
	selector := expr.ChildByFieldName("function")
	if selector == nil || selector.Type() != "field_expression" {
		return ""
	}
	field := selector.ChildByFieldName("field")
	if field == nil || field.Content(src) != "expect" && field.Content(src) != "unwrap" {
		return ""
	}
	inner := selector.ChildByFieldName("value")
	if inner == nil || inner.Type() != "call_expression" {
		return ""
	}
	callee := inner.ChildByFieldName("function")
	if callee == nil || callee.Type() != "scoped_identifier" {
		return ""
	}
	owner, method, ok := strings.Cut(callee.Content(src), "::")
	if !ok || strings.Contains(method, "::") || !rustConcreteTypeName(owner) {
		return ""
	}
	fn := findEnclosingRustContainer(expr, "function_item")
	if fn == nil || fn.ChildByFieldName("type_parameters") != nil {
		return ""
	}
	body := fn.ChildByFieldName("body")
	binding := expr.Parent()
	if body == nil || binding == nil || binding.Parent() == nil || binding.Parent().StartByte() != body.StartByte() {
		return ""
	}
	module := rustModuleBody(fn)
	if module == nil || rustScopeMayBind(body, owner, src) || rustNestedInBlock(fn, module) {
		return ""
	}
	if rustInheritsType(module, owner, src) {
		if rustOwnsNominalType(module, owner, src) {
			return ""
		}
		module = rustModuleBody(module.Parent())
	}
	if module == nil || !rustOwnsNominalType(module, owner, src) {
		return ""
	}

	var match *sitter.Node
	for _, def := range defs {
		if def.owner != owner {
			continue
		}
		name := def.node.ChildByFieldName("name")
		scope := rustModuleBody(def.node)
		if name == nil || name.Content(src) != method || scope == nil || scope.StartByte() != module.StartByte() {
			continue
		}
		impl := def.node.Parent().Parent()
		if impl == nil || impl.Type() != "impl_item" || impl.ChildByFieldName("trait") != nil {
			continue
		}
		if parent := impl.Parent(); parent == nil || parent.StartByte() != module.StartByte() {
			continue
		}
		if ty := impl.ChildByFieldName("type"); ty == nil || ty.Content(src) != owner {
			continue
		}
		if match != nil || impl.ChildByFieldName("type_parameters") != nil || def.node.ChildByFieldName("type_parameters") != nil {
			return ""
		}
		params := def.node.ChildByFieldName("parameters")
		if params == nil || params.NamedChildCount() > 0 && params.NamedChild(0).Type() == "self_parameter" {
			return ""
		}
		match = def.node
	}
	if match != nil && rustFnQualifiers(match, src)["is_async"] != true && rustReturnsStandardSelfResult(match, module, src) {
		return owner
	}
	return ""
}

func rustModuleBody(node *sitter.Node) *sitter.Node {
	for p := node.Parent(); p != nil; p = p.Parent() {
		if p.Type() == "source_file" || p.Type() == "declaration_list" && p.Parent() != nil && p.Parent().Type() == "mod_item" {
			return p
		}
	}
	return nil
}

func rustInheritsType(module *sitter.Node, name string, src []byte) bool {
	if module.Type() == "source_file" {
		return false
	}
	for i := 0; i < int(module.NamedChildCount()); i++ {
		item := module.NamedChild(i)
		if item.Type() == "use_declaration" {
			if arg := item.ChildByFieldName("argument"); arg != nil && arg.Content(src) == "super::"+name {
				return true
			}
		}
	}
	return false
}

func rustOwnsNominalType(module *sitter.Node, name string, src []byte) bool {
	for i := 0; i < int(module.NamedChildCount()); i++ {
		item := module.NamedChild(i)
		switch item.Type() {
		case "struct_item", "enum_item", "union_item":
			if id := item.ChildByFieldName("name"); id != nil && id.Content(src) == name {
				return true
			}
		}
	}
	return false
}

// Treat glob imports and plausible local aliases as ambiguous rather than
// guessing whether they refer to the prelude or the intended local type.
func rustScopeMayBind(scope *sitter.Node, name string, src []byte) bool {
	return rustScopeMayBindWithNamedUses(scope, name, src, true)
}

// A resolver that verifies explicit named imports can still reject local
// items or globs without treating that named import itself as a shadow.
func rustScopeMayBindWithNamedUses(scope *sitter.Node, name string, src []byte, countNamedUses bool) bool {
	for i := 0; i < int(scope.NamedChildCount()); i++ {
		item := scope.NamedChild(i)
		for _, field := range []string{"name", "alias"} {
			if id := item.ChildByFieldName(field); id != nil && id.Content(src) == name {
				return true
			}
		}
		if item.Type() == "use_declaration" {
			if arg := item.ChildByFieldName("argument"); arg != nil {
				text := arg.Content(src)
				if strings.Contains(text, "*") || (countNamedUses && containsRustIdentifier(text, name)) {
					return true
				}
			}
		}
	}
	return false
}

func containsRustIdentifier(text, name string) bool {
	for _, word := range strings.FieldsFunc(text, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if word == name {
			return true
		}
	}
	return false
}

func rustReturnsStandardSelfResult(fn, module *sitter.Node, src []byte) bool {
	ret := fn.ChildByFieldName("return_type")
	if ret == nil || ret.Type() != "generic_type" || ret.NamedChildCount() != 2 {
		return false
	}
	head, args := ret.NamedChild(0), ret.NamedChild(1)
	if args.Type() != "type_arguments" || args.NamedChildCount() != 2 || args.NamedChild(0).Content(src) != "Self" {
		return false
	}
	switch head.Content(src) {
	case "Result":
		return !bytes.Contains(src, []byte("no_implicit_prelude")) && !rustScopeMayBind(module, "Result", src)
	case "::std::result::Result", "::core::result::Result":
		return true
	case "std::result::Result":
		return !rustScopeMayBind(module, "std", src)
	case "core::result::Result":
		return !rustScopeMayBind(module, "core", src)
	}
	return false
}

// A type declared in an enclosing block shadows the module's type of the
// same name for nested functions; module-level proof does not apply there.
func rustNestedInBlock(fn, module *sitter.Node) bool {
	for p := fn.Parent(); p != nil && !p.Equal(module); p = p.Parent() {
		if p.Type() == "block" {
			return true
		}
	}
	return false
}

// rustNonBindingMacro reports the standard formatting and assertion macros,
// which evaluate their operands but never introduce a binding at the call site.
func rustNonBindingMacro(n *sitter.Node, src []byte) bool {
	m := n.ChildByFieldName("macro")
	if m == nil {
		return false
	}
	switch m.Content(src) {
	case "assert", "assert_eq", "assert_ne", "debug_assert", "debug_assert_eq", "debug_assert_ne",
		"println", "print", "eprintln", "eprint", "format", "write", "writeln", "panic", "dbg", "vec":
		return true
	}
	return false
}
