package rustparams

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// ReturnShape keeps the whole type separate from its iterable element. The
// latter is not necessarily a tuple, even if a nested type mentions one.
type ReturnShape struct {
	Value    ReturnType
	Item     ReturnType
	Iterator string // Iterator, IntoIterator or a collection with a known item
}

type ReturnType struct {
	Key   string
	Tuple int // positive for a nonempty tuple, -1 for a known non-tuple, 0 if unresolved
}

func returnShape(t *sitter.Node, src []byte, imports map[string]string) ReturnShape {
	if t == nil {
		return ReturnShape{Value: ReturnType{Key: "()", Tuple: -1}}
	}
	r := ReturnShape{Value: readReturnType(t, src, imports)}
	if kind, item := iteratorItem(t, src); kind != "" {
		r.Iterator = kind
		r.Value.Tuple = -1
		if item != nil {
			r.Item = readReturnType(item, src, imports)
		}
	}
	return r
}

// ExpectedTypeKey records an explicit caller annotation without guessing
// whether names in its scope refer to imports in the callee's module.
func ExpectedTypeKey(t *sitter.Node, src []byte) string {
	var b strings.Builder
	writeTypeTokens(&b, t, src, nil, nil)
	return b.String()
}

func readReturnType(t *sitter.Node, src []byte, imports map[string]string) ReturnType {
	var b strings.Builder
	var uses []importUse
	writeTypeTokens(&b, t, src, imports, &uses)
	key := b.String()
	if len(uses) != 0 {
		key = (typeSource{raw: key, uses: uses}).expanded()
	}
	return ReturnType{Key: key, Tuple: TupleArity(t)}
}

// TupleArity counts only immediate slots. A wildcard is an anonymous node;
// a rest pattern is not an exact arity constraint. (x) isn't a one-tuple.
func TupleArity(t *sitter.Node) int {
	if t == nil {
		return 0
	}
	switch t.Type() {
	case "primitive_type", "unit_type", "array_type":
		return -1
	case "reference_type":
		return TupleArity(t.ChildByFieldName("type"))
	case "reference_pattern", "mut_pattern", "ref_pattern":
		for child := range t.NamedChildren() {
			if n := TupleArity(child); n > 0 {
				return n
			}
		}
		return 0
	case "tuple_type", "tuple_pattern", "tuple_expression":
	default:
		return 0
	}
	count, comma := 0, false
	for i, n := 0, int(t.ChildCount()); i < n; i++ {
		switch t.Child(i).Type() {
		case "(", ")", "line_comment", "block_comment", "attribute_item":
		case ",":
			comma = true
		case "remaining_field_pattern", "..", "range_expression":
			return 0
		default:
			count++
		}
	}
	if !comma {
		return 0
	}
	return count
}

// Inspect only bounds on the returned type, not arbitrary descendants such
// as the input of an impl Fn or the Item of an unrelated nested iterator.
func iteratorItem(t *sitter.Node, src []byte) (string, *sitter.Node) {
	switch t.Type() {
	case "array_type":
		return "array", t.ChildByFieldName("element")
	case "abstract_type", "dynamic_type", "bounded_type":
		for child := range t.NamedChildren() {
			if child.Type() == "type_identifier" {
				switch child.Content(src) {
				case "Iterator", "IntoIterator":
					return child.Content(src), nil
				}
			}
			if kind, item := iteratorItem(child, src); kind != "" {
				return kind, item
			}
		}
	case "generic_type":
		head, args := t.ChildByFieldName("type"), t.ChildByFieldName("type_arguments")
		if head == nil || args == nil {
			return "", nil
		}
		name := strings.TrimPrefix(head.Content(src), "::")
		switch name {
		case "Box", "std::boxed::Box":
			if inner := args.NamedChild(0); inner != nil {
				return iteratorItem(inner, src)
			}
		case "Vec", "std::vec::Vec":
			return "Vec", args.NamedChild(0)
		case "Iterator", "std::iter::Iterator", "core::iter::Iterator", "DoubleEndedIterator", "ExactSizeIterator", "FusedIterator",
			"IntoIterator", "std::iter::IntoIterator", "core::iter::IntoIterator":
			kind := "Iterator"
			if strings.HasSuffix(name, "IntoIterator") {
				kind = "IntoIterator"
			}
			for arg := range args.NamedChildren() {
				if arg.Type() == "type_binding" && arg.ChildByFieldName("name").Content(src) == "Item" {
					return kind, arg.ChildByFieldName("type")
				}
			}
			return kind, nil
		}
	}
	return "", nil
}
