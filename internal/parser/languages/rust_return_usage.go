package languages

import (
	"strconv"
	"strings"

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
		// The coarse condition label also covers comparisons, adapters,
		// if-let scrutinees and match scrutinees. Only a direct walk to
		// a bool sink is evidence the result itself must be bool.
		kind = rustBoolConditionConsumer(call, src)
	}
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

// rustBoolConditionConsumer reports "condition" when the call's value
// reaches an if/while condition or a match guard through nothing but
// parentheses, &&/|| operands and (as "await_condition") .await — the
// shapes whose operands must be bool itself. A ! on the way stamps
// "negated_condition"/"negated_await_condition" instead: Not is
// overloaded, so the analysis judges those by the proposed type's
// concrete evidence (a std Result is a mismatch; an unknown type
// stays unknown, never clean). Any other first consumer stops the
// walk: comparison, method adapter, reference, ?, let pattern
// (if let/while let), or field/index access.
func rustBoolConditionConsumer(call *sitter.Node, src []byte) string {
	child, parent := call, call.Parent()
	awaited, negated := false, false
	for hops := 0; parent != nil && hops < returnUsageMaxHops; hops++ {
		switch parent.Type() {
		case "parenthesized_expression":
			child, parent = parent, parent.Parent()
		case "await_expression":
			operand := parent.NamedChild(0)
			if operand == nil || !sameSpan(operand, child) {
				return ""
			}
			awaited = true
			child, parent = parent, parent.Parent()
		case "unary_expression":
			if parent.NamedChildCount() != 1 || !sameSpan(parent.NamedChild(0), child) || !rustNegation(parent, src) {
				return ""
			}
			negated = true
			child, parent = parent, parent.Parent()
		case "binary_expression":
			op := parent.ChildByFieldName("operator")
			if op == nil || op.Content(src) != "&&" && op.Content(src) != "||" ||
				!rustOperandField(parent, child, "left") && !rustOperandField(parent, child, "right") {
				return ""
			}
			child, parent = parent, parent.Parent()
		case "if_expression", "while_expression":
			if !rustOperandField(parent, child, "condition") {
				return ""
			}
			return rustConditionKind(awaited, negated)
		case "match_pattern":
			// A match guard hangs off the match_pattern node as its
			// condition field.
			if !rustOperandField(parent, child, "condition") {
				return ""
			}
			return rustConditionKind(awaited, negated)
		default:
			return ""
		}
	}
	return ""
}

func rustConditionKind(awaited, negated bool) string {
	kind := "condition"
	if awaited {
		kind = "await_condition"
	}
	if negated {
		return "negated_" + kind
	}
	return kind
}

// rustNegation reports whether a unary expression's operator is !,
// read from its first unnamed child (the grammar's operator token).
func rustNegation(n *sitter.Node, src []byte) bool {
	for i := range n.ChildCount() {
		if c := n.Child(int(i)); c != nil && !c.IsNamed() && strings.TrimSpace(c.Content(src)) == "!" {
			return true
		}
	}
	return false
}

func rustOperandField(parent, child *sitter.Node, field string) bool {
	c := parent.ChildByFieldName(field)
	return c != nil && sameSpan(c, child)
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
