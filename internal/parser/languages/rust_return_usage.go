package languages

import (
	"strconv"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/rustparams"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Keep the ordinary return-usage label. It cannot by itself distinguish
// let (a, b) = f() from let pair = f(), or a method receiver from an argument.
func stampRustReturnUsage(edge *graph.Edge, call *sitter.Node, src []byte) {
	if call == nil { // calls recovered from macro tokens have no expression tree
		return
	}
	stampReturnUsage(edge, classifyReturnUsage(call, src, rustReturnUsageSpec))
	kind, pattern, annotation := rustReturnConsumer(call, src)
	if kind == "" {
		return
	}
	if edge.Meta == nil {
		edge.Meta = map[string]any{}
	}
	edge.Meta["rust_return_consumer"] = kind
	arity := rustparams.TupleArity(pattern)
	if annotation != nil {
		if n := rustparams.TupleArity(annotation); n > 0 {
			arity = n
		}
		edge.Meta["rust_return_expected"] = rustparams.ExpectedTypeKey(annotation, src)
	}
	if arity > 0 {
		edge.Meta["rust_tuple_arity"] = strconv.Itoa(arity)
	}
}

func rustReturnConsumer(call *sitter.Node, src []byte) (kind string, pattern, annotation *sitter.Node) {
	parent := call.Parent()
	for parent != nil && (parent.Type() == "parenthesized_expression" || parent.Type() == "await_expression") {
		call, parent = parent, parent.Parent()
	}
	if parent == nil {
		return
	}
	switch parent.Type() {
	case "for_expression":
		if call.Equal(parent.ChildByFieldName("value")) {
			return "for", parent.ChildByFieldName("pattern"), nil
		}
	case "let_declaration", "let_condition":
		if call.Equal(parent.ChildByFieldName("value")) {
			pattern, annotation = parent.ChildByFieldName("pattern"), parent.ChildByFieldName("type")
		}
	case "assignment_expression":
		if call.Equal(parent.ChildByFieldName("right")) {
			pattern = parent.ChildByFieldName("left")
		}
	case "field_expression":
		if call.Equal(parent.ChildByFieldName("value")) {
			return rustIteratorConsumer(parent, src)
		}
	}
	if pattern != nil && (pattern.Type() == "tuple_pattern" || pattern.Type() == "tuple_expression") ||
		annotation != nil && annotation.Type() == "tuple_type" {
		kind = "tuple"
	}
	return
}

// Only the first operation on the returned value establishes a constraint
// on its item. A pattern downstream of map, zip or enumerate can instead
// destructure an entirely different type.
func rustIteratorConsumer(field *sitter.Node, src []byte) (string, *sitter.Node, *sitter.Node) {
	name, call, types := rustIteratorCall(field, src)
	consumer := name
	switch name {
	case "count":
		return name, nil, nil
	case "into_iter", "iter", "iter_mut":
		// These preserve tuple arity; iter and iter_mut borrow the item.
		// Look through this one conversion, never through an adaptor.
		outer := call.Parent()
		if outer == nil || !call.Equal(outer.ChildByFieldName("value")) {
			return name, nil, nil
		}
		switch outer.Type() {
		case "for_expression":
			return name, outer.ChildByFieldName("pattern"), nil
		case "field_expression":
			name, call, types = rustIteratorCall(outer, src)
		default:
			return name, nil, nil
		}
	}
	switch name {
	case "collect":
		var typ *sitter.Node
		if types != nil {
			typ = types.NamedChild(0)
		} else if p := call.Parent(); p != nil && p.Type() == "let_declaration" {
			typ = p.ChildByFieldName("type")
		}
		if typ != nil && typ.Type() == "generic_type" && typ.ChildByFieldName("type").Content(src) == "Vec" {
			return consumer, nil, typ.ChildByFieldName("type_arguments").NamedChild(0)
		}
	case "next":
		if p := call.Parent(); p != nil && (p.Type() == "let_condition" || p.Type() == "let_declaration") {
			pat := p.ChildByFieldName("pattern")
			if pat != nil && pat.Type() == "tuple_struct_pattern" && pat.NamedChildCount() == 2 && pat.NamedChild(0).Content(src) == "Some" {
				return consumer, pat.NamedChild(1), nil
			}
		}
	case "map", "filter", "filter_map", "flat_map", "for_each", "any", "all", "find", "find_map", "position", "inspect", "take_while", "skip_while":
		args := call.ChildByFieldName("arguments")
		if args != nil && args.NamedChildCount() == 1 && args.NamedChild(0).Type() == "closure_expression" {
			params := args.NamedChild(0).ChildByFieldName("parameters")
			if params != nil && params.NamedChildCount() == 1 {
				pat := params.NamedChild(0)
				if pat.Type() == "parameter" {
					pattern, typ := rustparams.Binding(pat)
					return consumer, pattern, typ
				}
				return consumer, pat, nil
			}
		}
	default:
		if name == consumer {
			return "", nil, nil
		}
	}
	return consumer, nil, nil
}

func rustIteratorCall(field *sitter.Node, src []byte) (string, *sitter.Node, *sitter.Node) {
	method, call := field.ChildByFieldName("field"), field.Parent()
	var types *sitter.Node
	if call != nil && call.Type() == "generic_function" {
		types, call = call.ChildByFieldName("type_arguments"), call.Parent()
	}
	if method == nil || call == nil || call.Type() != "call_expression" {
		return "", nil, nil
	}
	return method.Content(src), call, types
}
