package rustparams

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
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
func ParseReturnType(signature string, foreign bool, imports map[string]string) (*ProjectionType, bool) {
	fn, src, effective, closeTree, ok := parseProjectionFn(signature, imports)
	if !ok {
		return nil, false
	}
	defer closeTree()
	if rt := fn.ChildByFieldName("return_type"); rt != nil {
		return projectionType(rt, src, effective), true
	}
	return &ProjectionType{Key: "()", Kind: "tuple", Len: 0}, true
}

// ParseTypeText parses a standalone type spelling (a struct field's
// declared type) by reading it as a synthetic function's return type.
func ParseTypeText(text string, imports map[string]string) (*ProjectionType, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, false
	}
	return ParseReturnType("fn __projection_check() -> "+text, false, imports)
}

// parseProjectionFn mirrors ParseWithImports' declaration finding so the
// projection view sees the same grammar evidence as parameter checks.
func parseProjectionFn(signature string, imports map[string]string) (*sitter.Node, []byte, map[string]string, func(), bool) {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return nil, nil, nil, nil, false
	}
	src := append([]byte(sig), '\n', ';')
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return nil, nil, nil, nil, false
	}
	fail := func() (*sitter.Node, []byte, map[string]string, func(), bool) {
		tree.Close()
		return nil, nil, nil, nil, false
	}
	root := tree.RootNode()
	if root.HasError() {
		return fail()
	}
	var fn *sitter.Node
	for item := range root.NamedChildren() {
		switch item.Type() {
		case "line_comment", "block_comment", "attribute_item":
			if fn != nil {
				return fail()
			}
		case "empty_statement":
			if int(item.StartByte()) != len(src)-1 {
				return fail()
			}
		case "function_item", "function_signature_item":
			if fn != nil {
				return fail()
			}
			fn = item
		default:
			return fail()
		}
	}
	if fn == nil {
		return fail()
	}
	if len(imports) != 0 {
		imports = unshadowedImports(imports, fn.ChildByFieldName("type_parameters"), src)
	}
	return fn, src, imports, func() { tree.Close() }, true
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
