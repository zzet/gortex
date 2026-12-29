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

	// Async is the declaration's async modifier. An async call returns
	// a Future whose output is Value; a sync call returns Value itself,
	// so identical Value keys can still be incompatible at a site.
	Async bool
	// Bool classifies Value itself at the top level; AwaitedBool does
	// the same for the output of a proper Future bound (impl/dyn
	// Future<Output = T>, Pin/Box/Ready wrappers). Both stay Unknown
	// for aliases, generics and other spellings this package cannot
	// prove — never guessed from a nested or qualified lookalike.
	Bool        BoolEvidence
	AwaitedBool BoolEvidence
	// NegatedBool classifies !Value and AwaitedNegatedBool the awaited
	// output under !. They differ from Bool only where std's Not
	// impls reach: a single immutable reference (&bool, with or
	// without a lifetime) forwards Not, while &mut, nested references
	// and custom references stay Unknown.
	NegatedBool        BoolEvidence
	AwaitedNegatedBool BoolEvidence
}

// BoolEvidence is the top-level bool classification of a declared type.
type BoolEvidence int

const (
	BoolEvidenceUnknown BoolEvidence = iota
	BoolEvidenceYes                  // the type itself is bool
	BoolEvidenceNo                   // the type is provably not bool
)

type ReturnType struct {
	Key   string
	Tuple int // positive for a nonempty tuple, -1 for a known non-tuple, 0 if unresolved
}

func returnShape(t *sitter.Node, src []byte, imports map[string]string) ReturnShape {
	if t == nil {
		return ReturnShape{Value: ReturnType{Key: "()", Tuple: -1}, Bool: BoolEvidenceNo, AwaitedBool: BoolEvidenceNo, NegatedBool: BoolEvidenceNo, AwaitedNegatedBool: BoolEvidenceNo}
	}
	r := ReturnShape{Value: readReturnType(t, src, imports)}
	r.Bool, r.NegatedBool = declaredBoolEvidence(t, src)
	r.AwaitedBool, r.AwaitedNegatedBool = futureOutputBoolEvidence(t, src)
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

// declaredBoolEvidence classifies the declared type itself, top level
// only. Well-known generic heads must match their exact std path (or
// the bare prelude name, as iteratorItem accepts): a qualified
// lookalike such as other::Result stays Unknown, as do aliases and
// generic parameters. A reference is never bool (a condition site does
// not dereference), and a tuple is never bool.
func declaredBoolEvidence(t *sitter.Node, src []byte) (direct, negated BoolEvidence) {
	switch t.Type() {
	case "never_type":
		// The diverging type coerces to bool (and to any other type),
		// so a bool -> ! change can never break a condition site.
		return BoolEvidenceYes, BoolEvidenceYes
	case "primitive_type":
		if t.Content(src) == "bool" {
			return BoolEvidenceYes, BoolEvidenceYes
		}
		return BoolEvidenceNo, BoolEvidenceNo
	case "unit_type", "tuple_type", "array_type", "slice_type", "pointer_type":
		return BoolEvidenceNo, BoolEvidenceNo
	case "reference_type":
		// A condition does not dereference. The standard Not impl for
		// &bool does, but that is not evidence for &mut T or &&T.
		inner := t.ChildByFieldName("type")
		if inner == nil || inner.Type() != "primitive_type" {
			return BoolEvidenceNo, BoolEvidenceUnknown
		}
		for i := 0; i < int(t.ChildCount()); i++ {
			if c := t.Child(i); c.Type() == "mutable_specifier" || c.Type() == "mut" {
				return BoolEvidenceNo, BoolEvidenceUnknown
			}
		}
		if inner.Content(src) == "bool" {
			return BoolEvidenceNo, BoolEvidenceYes
		}
		return BoolEvidenceNo, BoolEvidenceNo
	case "parenthesized_type":
		if inner := t.NamedChild(0); inner != nil {
			return declaredBoolEvidence(inner, src)
		}
	case "generic_type":
		head := t.ChildByFieldName("type")
		if head == nil {
			return BoolEvidenceUnknown, BoolEvidenceUnknown
		}
		switch strings.TrimPrefix(head.Content(src), "::") {
		case "Result", "std::result::Result", "core::result::Result",
			"Option", "std::option::Option", "core::option::Option":
			return BoolEvidenceNo, BoolEvidenceNo
		}
	}
	return BoolEvidenceUnknown, BoolEvidenceUnknown
}

// futureOutputBoolEvidence classifies what .await yields for a sync
// declared type, looking only at proper Future bounds: a direct
// impl/dyn Future<Output = T> bound, or Pin/Box/Ready wrappers around
// one. A nested Output binding inside any other type proves nothing.
func futureOutputBoolEvidence(t *sitter.Node, src []byte) (direct, negated BoolEvidence) {
	switch t.Type() {
	case "abstract_type", "dynamic_type", "bounded_type", "trait_object_type":
		for child := range t.NamedChildren() {
			if output := futureBoundOutput(child, src); output != nil {
				return declaredBoolEvidence(output, src)
			}
		}
		return BoolEvidenceUnknown, BoolEvidenceUnknown
	case "generic_type":
		head, args := t.ChildByFieldName("type"), t.ChildByFieldName("type_arguments")
		if head == nil || args == nil {
			return BoolEvidenceUnknown, BoolEvidenceUnknown
		}
		switch strings.TrimPrefix(head.Content(src), "::") {
		case "Box", "std::boxed::Box", "Pin", "std::pin::Pin":
			if inner := args.NamedChild(0); inner != nil {
				return futureOutputBoolEvidence(inner, src)
			}
		case "Ready", "std::future::Ready", "core::future::Ready":
			if inner := args.NamedChild(0); inner != nil {
				return declaredBoolEvidence(inner, src)
			}
		case "Result", "std::result::Result", "core::result::Result",
			"Option", "std::option::Option", "core::option::Option":
			return BoolEvidenceNo, BoolEvidenceNo
		}
	case "reference_type":
		if inner := t.ChildByFieldName("type"); inner != nil {
			return futureOutputBoolEvidence(inner, src)
		}
	case "parenthesized_type":
		if inner := t.NamedChild(0); inner != nil {
			return futureOutputBoolEvidence(inner, src)
		}
	case "never_type":
		return BoolEvidenceYes, BoolEvidenceYes
	case "primitive_type", "unit_type", "tuple_type", "array_type", "slice_type", "pointer_type":
		return BoolEvidenceNo, BoolEvidenceNo
	}
	return BoolEvidenceUnknown, BoolEvidenceUnknown
}

// Return only the Output binding of an exact Future bound.
func futureBoundOutput(bound *sitter.Node, src []byte) *sitter.Node {
	if bound.Type() != "generic_type" {
		return nil
	}
	head := bound.ChildByFieldName("type")
	if head == nil {
		return nil
	}
	switch strings.TrimPrefix(head.Content(src), "::") {
	case "Future", "std::future::Future", "core::future::Future":
	default:
		return nil
	}
	args := bound.ChildByFieldName("type_arguments")
	if args == nil {
		return nil
	}
	for arg := range args.NamedChildren() {
		if arg.Type() != "type_binding" {
			continue
		}
		name, typ := arg.ChildByFieldName("name"), arg.ChildByFieldName("type")
		if name != nil && typ != nil && name.Content(src) == "Output" {
			return typ
		}
	}
	return nil
}
