package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// kotlinScopedReceiverType looks up what name refers to at the call site and
// returns the type it was declared with. The file-wide type env can't hold
// parameters, because two functions in a file often use the same parameter
// name for different types.
//
// bound is true when a parameter, a constructor property or a loop / catch /
// when variable declares the name. typ is then "" when the declaration has no
// type worth recording, and the caller must not fall back to the env: an entry
// there belongs to another declaration. bound is false for local variables and
// body properties, which the env already covers.
func kotlinScopedReceiverType(call *sitter.Node, name string, src []byte) (typ string, bound bool) {
	if call == nil {
		return "", false
	}
	for child, n := call, call.Parent(); n != nil; child, n = n, n.Parent() {
		switch n.Type() {
		case "statements":
			if declared, untyped := kotlinDeclaresProperty(n, child, name, src); declared {
				return "", untyped
			}
		case "for_statement", "catch_block":
			if kotlinBindsName(n, name, src) {
				return "", true
			}
		case "when_expression":
			if subject := firstChildOfType(n, "when_subject"); subject != nil && kotlinBindsName(subject, name, src) {
				return "", true
			}
		case "function_declaration", "anonymous_function":
			if p, vararg := kotlinFindParameter(n, name, src); p != nil {
				if vararg {
					return "", true
				}
				return kotlinReceiverTypeOf(p, src), true
			}
		case "class_body", "enum_class_body":
			if declared, untyped := kotlinDeclaresProperty(n, nil, name, src); declared {
				return "", untyped
			}
		case "class_declaration":
			if p := kotlinFindCtorProperty(n, name, src); p != nil {
				return kotlinReceiverTypeOf(p, src), true
			}
			// Only an inner class can reach the outer instance.
			if n.Parent() != nil && n.Parent().Type() == "class_body" && !kotlinIsInnerClass(n, src) {
				return "", false
			}
		case "object_declaration", "companion_object":
			return "", false
		}
	}
	return "", false
}

// kotlinImplicitReceiverType returns the type a bare call inside an extension
// function runs on: `format(x)` in `fun PriceFormatter.print()` is
// `this.format(x)`. It is "" when the file declares another function called
// name, or when a variable of that name is what gets called. It is also "" in
// a lambda or an object expression, where `this` can be something else.
func kotlinImplicitReceiverType(call *sitter.Node, name string, src []byte, result *parser.ExtractionResult) string {
	if call == nil {
		return ""
	}
	for n := call.Parent(); n != nil; n = n.Parent() {
		switch n.Type() {
		case "lambda_literal", "object_literal", "anonymous_function", "class_declaration":
			return ""
		case "function_declaration":
			recv := firstChildOfType(n, "receiver_type")
			if recv == nil {
				return ""
			}
			typ := kotlinReceiverTypeOf(recv, src)
			if typ == "" {
				return ""
			}
			if _, bound := kotlinScopedReceiverType(call, name, src); bound {
				return ""
			}
			for _, d := range result.Nodes {
				if d.Name != name || (d.Kind != graph.KindFunction && d.Kind != graph.KindMethod) {
					continue
				}
				if owner, _ := d.Meta["receiver"].(string); owner != typ {
					return ""
				}
			}
			return typ
		}
	}
	return ""
}

// kotlinDeclaresProperty reports whether body directly declares a property
// called name, looking only at the children before stop when it is given.
// untyped is true for a destructuring declaration, which the type env skips.
func kotlinDeclaresProperty(body, stop *sitter.Node, name string, src []byte) (declared, untyped bool) {
	for c := range body.NamedChildren() {
		if stop != nil && c.StartByte() >= stop.StartByte() {
			break
		}
		if c.Type() != "property_declaration" {
			continue
		}
		if v := firstChildOfType(c, "variable_declaration"); v != nil {
			if kotlinBindsName(v, name, src) {
				return true, false
			}
			continue
		}
		if m := firstChildOfType(c, "multi_variable_declaration"); m != nil && kotlinBindsName(m, name, src) {
			return true, true
		}
	}
	return false, false
}

// kotlinBindsName reports whether n introduces name, either as its own first
// identifier or through the variable declarations it holds. Identifiers of a
// for or when header are expressions, such as the iterated value.
func kotlinBindsName(n *sitter.Node, name string, src []byte) bool {
	if n.Type() == "variable_declaration" || n.Type() == "catch_block" {
		id := firstChildOfType(n, "simple_identifier")
		return id != nil && id.Content(src) == name
	}
	for c := range n.NamedChildren() {
		if (c.Type() == "variable_declaration" || c.Type() == "multi_variable_declaration") && kotlinBindsName(c, name, src) {
			return true
		}
	}
	return false
}

// kotlinFindParameter returns fn's parameter called name. The grammar puts the
// modifiers in a sibling before the parameter, so vararg is read from there.
func kotlinFindParameter(fn *sitter.Node, name string, src []byte) (param *sitter.Node, vararg bool) {
	params := firstChildOfType(fn, "function_value_parameters")
	if params == nil {
		return nil, false
	}
	for c := range params.NamedChildren() {
		switch c.Type() {
		case "parameter_modifiers":
			vararg = strings.Contains(c.Content(src), "vararg")
		case "parameter":
			if id := firstChildOfType(c, "simple_identifier"); id != nil && id.Content(src) == name {
				return c, vararg
			}
			vararg = false
		}
	}
	return nil, false
}

// kotlinFindCtorProperty returns the primary-constructor property called name.
// A parameter without val/var is skipped, since functions can't see it.
func kotlinFindCtorProperty(class *sitter.Node, name string, src []byte) *sitter.Node {
	pc := firstChildOfType(class, "primary_constructor")
	if pc == nil {
		return nil
	}
	for c := range pc.NamedChildren() {
		if c.Type() != "class_parameter" || firstChildOfType(c, "binding_pattern_kind") == nil {
			continue
		}
		if id := firstChildOfType(c, "simple_identifier"); id != nil && id.Content(src) == name {
			return c
		}
	}
	return nil
}

// kotlinReceiverTypeOf returns the declared type of a parameter, or of an
// extension function's receiver, without its package or outer class, type
// arguments and nullable marker. It is "" for primitives, function types and
// type parameters. A type parameter names no class, and recording it would make
// the resolver treat the receiver as a type from outside the repository.
func kotlinReceiverTypeOf(decl *sitter.Node, src []byte) string {
	name := kotlinBareTypeName(decl, src)
	for n := decl.Parent(); n != nil; n = n.Parent() {
		tps := firstChildOfType(n, "type_parameters")
		if tps == nil {
			continue
		}
		for tp := range tps.NamedChildren() {
			if id := firstChildOfType(tp, "type_identifier"); id != nil && id.Content(src) == name {
				return ""
			}
		}
	}
	return normalizeKotlinTypeName(name)
}

func kotlinIsInnerClass(class *sitter.Node, src []byte) bool {
	mods := firstChildOfType(class, "modifiers")
	if mods == nil {
		return false
	}
	for c := range mods.NamedChildren() {
		if strings.TrimSpace(c.Content(src)) == "inner" {
			return true
		}
	}
	return false
}
