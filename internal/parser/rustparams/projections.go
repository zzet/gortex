package rustparams

import (
	"strconv"
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// ProjectionType is a structural view of one Rust type expression for
// checking return-value projections (field, index, ?, .await) against a
// proposed return type. It is deliberately narrower than the grammar:
// anything it cannot describe becomes Kind "opaque" with only a token
// Key, so callers stay conservative instead of guessing a shape.
type ProjectionType struct {
	Key  string
	Kind string // named, tuple, array, slice, ref, ptr, paren, opaque

	Path string // named head as written, e.g. "Vec" or "std::vec::Vec"
	Head string // last :: segment of Path

	Args  []*ProjectionType // generic type arguments of a named type
	Elems []*ProjectionType // tuple elements
	Elem  *ProjectionType   // array/slice element
	Inner *ProjectionType   // ref/ptr/paren pointee
	Item  *ProjectionType   // Iterator/Future Output/Item binding, when present

	Len int // array literal length, -1 when not a literal
}

// ParseReturnType reads the return type of a Rust function signature in
// the stored spelling ("fn f(x: u8) -> Vec<Old>"). A signature with no
// return type returns the unit tuple. The boolean is false when the
// signature does not parse as one complete declaration.
func ParseReturnType(signature string, imports map[string]string) (*ProjectionType, bool) {
	ret, _, ok := ParseReturnSignature(signature, imports)
	return ret, ok
}

// ParseReturnSignature additionally reports whether the declaration is
// async: stored async signatures spell the output type directly, so
// asyncness is evidence a return-type comparison must carry separately.
func ParseReturnSignature(signature string, imports map[string]string) (*ProjectionType, bool, bool) {
	fn, src, effective, closeTree, ok := parseRustDeclaration(signature, imports)
	if !ok {
		return nil, false, false
	}
	defer closeTree()
	async := false
	mods := fn.ChildByFieldName("function_modifiers")
	if mods == nil {
		for i := 0; i < int(fn.ChildCount()); i++ {
			if c := fn.Child(i); c != nil && c.Type() == "function_modifiers" {
				mods = c
				break
			}
		}
	}
	if mods != nil {
		for _, word := range strings.Fields(mods.Content(src)) {
			if word == "async" {
				async = true
			}
		}
	}
	if rt := fn.ChildByFieldName("return_type"); rt != nil {
		return projectionType(rt, src, effective), async, true
	}
	return &ProjectionType{Key: "()", Kind: "tuple", Len: 0}, async, true
}

// ParseTypeText parses a standalone type spelling (a struct field's
// declared type) by reading it as a synthetic function's return type.
func ParseTypeText(text string, imports map[string]string) (*ProjectionType, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, false
	}
	return ParseReturnType("fn __projection_check() -> "+text, imports)
}

func projectionKey(n *sitter.Node, src []byte, imports map[string]string) string {
	var b strings.Builder
	var uses []importUse
	writeTypeTokens(&b, n, src, imports, &uses)
	key := b.String()
	if len(uses) != 0 {
		key = (typeSource{raw: key, uses: uses}).expanded()
	}
	return key
}

func projectionType(n *sitter.Node, src []byte, imports map[string]string) *ProjectionType {
	if n == nil {
		return &ProjectionType{Key: "()", Kind: "tuple", Len: 0}
	}
	t := &ProjectionType{Key: projectionKey(n, src, imports), Len: -1}
	child := func(field string) *sitter.Node { return n.ChildByFieldName(field) }
	conv := func(c *sitter.Node) *ProjectionType {
		if c == nil {
			return nil
		}
		return projectionType(c, src, imports)
	}
	switch n.Type() {
	case "reference_type":
		t.Kind = "ref"
		t.Inner = conv(child("type"))
	case "pointer_type":
		t.Kind = "ptr"
		t.Inner = conv(child("type"))
	case "parenthesized_type":
		t.Kind = "paren"
		if c := n.NamedChild(0); c != nil {
			t.Inner = conv(c)
		}
	case "tuple_type":
		t.Kind = "tuple"
		for c := range n.NamedChildren() {
			t.Elems = append(t.Elems, conv(c))
		}
	case "unit_type":
		t.Kind = "tuple"
	case "array_type":
		t.Kind = "array"
		t.Elem = conv(child("element"))
		if size := child("size"); size != nil {
			if v, err := strconv.Atoi(strings.TrimSpace(size.Content(src))); err == nil {
				t.Len = v
			}
		}
	case "slice_type":
		t.Kind = "slice"
		elem := child("type")
		if elem == nil {
			elem = n.NamedChild(0)
		}
		t.Elem = conv(elem)
	case "generic_type":
		t.Kind = "named"
		head := child("type")
		if head != nil {
			t.Path = strings.TrimPrefix(strings.TrimSpace(head.Content(src)), "::")
			t.Head = t.Path[strings.LastIndex(t.Path, "::")+1:]
		}
		if args := child("type_arguments"); args != nil {
			for c := range args.NamedChildren() {
				switch c.Type() {
				case "lifetime", "type_binding", "const_argument":
					if c.Type() == "type_binding" {
						t.Item = projectionBindingItem(c, src, imports)
					}
					continue
				}
				t.Args = append(t.Args, projectionType(c, src, imports))
			}
		}
	case "scoped_type_identifier", "scoped_identifier", "type_identifier", "primitive_type":
		t.Kind = "named"
		t.Path = strings.TrimPrefix(strings.TrimSpace(n.Content(src)), "::")
		t.Head = t.Path[strings.LastIndex(t.Path, "::")+1:]
	case "never_type":
		t.Kind = "named"
		t.Path = "!"
		t.Head = "!"
	case "abstract_type", "dynamic_type", "bounded_type", "trait_object_type":
		t.Kind = "opaque"
		t.Item = projectionItemBinding(n, src, imports)
	default:
		t.Kind = "opaque"
		t.Item = projectionItemBinding(n, src, imports)
	}
	return t
}

func projectionBindingItem(binding *sitter.Node, src []byte, imports map[string]string) *ProjectionType {
	name := binding.ChildByFieldName("name")
	if name == nil || name.Content(src) != "Item" && name.Content(src) != "Output" {
		return nil
	}
	return projectionType(binding.ChildByFieldName("type"), src, imports)
}

func projectionItemBinding(n *sitter.Node, src []byte, imports map[string]string) *ProjectionType {
	if n.Type() == "type_binding" {
		return projectionBindingItem(n, src, imports)
	}
	for c := range n.NamedChildren() {
		if item := projectionItemBinding(c, src, imports); item != nil {
			return item
		}
	}
	return nil
}
