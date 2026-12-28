package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/declparams"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// headerMeta returns the Meta of a function with the given header. decl is the
// node that holds the parameters.
func headerMeta(lang, header string, decl *sitter.Node, src []byte) map[string]any {
	meta := map[string]any{"signature": header}
	if count, ok := declparams.Count(lang, decl, src); ok {
		meta[graph.MetaParamCount] = count
	}
	return meta
}

// declHeader returns a declaration up to its body, on one line and without
// comments. A declaration without a body is returned whole.
func declHeader(decl, body *sitter.Node, src []byte) string {
	if decl == nil {
		return ""
	}
	end := decl.EndByte()
	if body != nil {
		end = body.StartByte()
	}
	return strings.TrimRight(declparams.Header(src, decl, decl.StartByte(), end), "; ")
}

func jsFunctionHeader(decl *sitter.Node, src []byte) string {
	return declHeader(decl, tsFunctionBody(decl), src)
}

func jsArrowHeader(arrow *sitter.Node, src []byte) string {
	if arrow == nil {
		return ""
	}
	return declHeader(arrow, arrow.ChildByFieldName("body"), src)
}

// jsArrowBindingHeader returns the header of an arrow function bound by
// `const name = ...`. binding is the one declarator of def that binds it.
// arrow is the function inside wrappers such as parentheses or `as T`, which
// are left out.
func jsArrowBindingHeader(def, binding, arrow *sitter.Node, src []byte) string {
	if def == nil || def.ChildCount() == 0 || binding == nil {
		return ""
	}
	return def.Child(0).Content(src) + " " + declHeader(binding, binding.ChildByFieldName("value"), src) + " " + jsArrowHeader(arrow, src)
}

// jsObjectMethodHeader returns the header of an object literal's method under
// its owner-qualified name.
func jsObjectMethodHeader(def, member *sitter.Node, name string, src []byte) string {
	if def == nil || member == nil {
		return ""
	}
	end := def.EndByte()
	if body := tsFunctionBody(def); body != nil {
		end = body.StartByte()
	}
	header := name + declparams.Header(src, def, member.EndByte(), end)
	if modifiers := declparams.Header(src, def, def.StartByte(), member.StartByte()); modifiers != "" {
		header = modifiers + " " + header
	}
	return header
}

func pyFunctionHeader(def *sitter.Node, src []byte) string {
	if def == nil {
		return ""
	}
	return strings.TrimSuffix(declHeader(def, def.ChildByFieldName("body"), src), ":")
}

func rubyMethodHeader(def *sitter.Node, src []byte) string {
	if def == nil {
		return ""
	}
	last := def.ChildByFieldName("parameters")
	if last == nil {
		last = def.ChildByFieldName("name")
	}
	if last == nil {
		return ""
	}
	return declparams.Header(src, def, def.StartByte(), last.EndByte())
}

// ocamlLetKeyword spells the start of a value definition; its bindings do not
// include it.
func ocamlLetKeyword(def *sitter.Node) string {
	for i := range int(def.ChildCount()) {
		if def.Child(i).Type() == "rec" {
			return "let rec "
		}
	}
	return "let "
}

// ocamlBindingHeader returns a let binding or method up to its `=`, together
// with the parameters of a `fun` it is bound to.
func ocamlBindingHeader(binding *sitter.Node, src []byte) string {
	body := binding.ChildByFieldName("body")
	if body == nil {
		return declHeader(binding, nil, src)
	}
	switch body.Type() {
	case "fun_expression":
		return declHeader(binding, body, src) + " " + ocamlBindingHeader(body, src)
	case "function_expression":
		return declHeader(binding, body, src) + " function"
	}
	return strings.TrimSpace(strings.TrimSuffix(declHeader(binding, body, src), "="))
}

// ocamlTypeHeader returns a `val` or `external` up to the end of its type.
func ocamlTypeHeader(decl *sitter.Node, src []byte) string {
	typ := decl.ChildByFieldName("type")
	if typ == nil {
		return declHeader(decl, nil, src)
	}
	return declparams.Header(src, decl, decl.StartByte(), typ.EndByte())
}
