// Package rustparams reads Rust function arguments from the declaration grammar.
package rustparams

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

// Binding returns the pattern and type of a typed, non-receiver argument.
// A destructuring pattern is one argument regardless of how many names it binds.
func Binding(decl *sitter.Node) (pattern, typ *sitter.Node) {
	if decl.Type() != "parameter" {
		return nil, nil
	}
	pattern = decl.ChildByFieldName("pattern")
	if pattern == nil || pattern.Type() == "self" {
		return nil, nil
	}
	return pattern, decl.ChildByFieldName("type")
}

// Shape retains the spelling of each explicit type for diagnostics, and its
// grammar tokens for comparisons that ignore formatting and comments.
type Shape struct {
	Types    []string
	Keys     []string
	Return   ReturnShape
	Variadic bool               // Types contains only the fixed prefix
	sources  map[int]typeSource // only parameters with an expanded import

	constraints []lifetimeConstraint
}

// A locally bound lifetime used by just one input is equivalent to elision.
// A repeated lifetime relates two input slots. An outer or bounded lifetime
// can impose a constraint even on one input. Neither is a different referent.
type lifetimeConstraint struct {
	slot, first int
	name        string // only for lifetimes we can't rename locally
}

// SameLifetimeConstraints compares input relationships, not the spelling of
// independent borrows. Call edges alone can't prove borrow compatibility.
func (s *Shape) SameLifetimeConstraints(other *Shape) bool {
	return slices.Equal(s.constraints, other.constraints)
}

type inputLifetimes struct {
	slot        int
	first       map[string]int // unbounded local name -> first slot, starting at 1
	constraints []lifetimeConstraint
}

func (l *inputLifetimes) bind(fn *sitter.Node, src []byte) {
	params := fn.ChildByFieldName("type_parameters")
	if params == nil {
		return
	}
	for p := range params.NamedChildren() {
		if p.Type() == "lifetime" || (p.Type() == "lifetime_parameter" && p.ChildByFieldName("bounds") == nil) {
			if l.first == nil {
				l.first = make(map[string]int)
			}
			l.first[p.Content(src)] = 0
		}
	}
	if len(l.first) == 0 {
		return
	}
	for p := range params.NamedChildren() {
		if bounds := p.ChildByFieldName("bounds"); bounds != nil {
			l.constrain(bounds, src)
		}
	}
	for item := range fn.NamedChildren() {
		if item.Type() == "where_clause" {
			l.constrain(item, src)
		}
	}
}

// A lifetime mentioned by another bound or by self isn't independent.
func (l *inputLifetimes) constrain(n *sitter.Node, src []byte) {
	if len(l.first) == 0 {
		return
	}
	if n.Type() == "lifetime" {
		delete(l.first, n.Content(src))
		return
	}
	for child := range n.NamedChildren() {
		l.constrain(child, src)
	}
}

func (l *inputLifetimes) record(name string) {
	if name == "'_" {
		return
	}
	first, local := l.first[name]
	if local && first == 0 {
		l.first[name] = l.slot
		return
	}
	if local {
		name = "" // identify a shared borrow by position, not binder spelling
	}
	l.constraints = append(l.constraints, lifetimeConstraint{slot: l.slot, first: first, name: name})
}

// An import use records which token in the original type was expanded. The
// offset lets us compare evidence for the same name even in nested types.
type importUse struct {
	start, end int
	path       string
}

type typeSource struct {
	raw  string
	uses []importUse
}

func (s *Shape) source(i int) typeSource {
	if original, ok := s.sources[i]; ok {
		return original
	}
	return typeSource{raw: s.Keys[i]}
}

// SameType compares independent declarations. Across files, only two
// absolute bindings can contradict identical source tokens: relative paths
// may refer to the same item through different modules or re-exports.
func (s *Shape) SameType(i int, other *Shape, sameFile bool) bool {
	equal := s.Keys[i] == other.Keys[i]
	if equal && sameFile {
		return true
	}
	a, b := s.source(i), other.source(i)
	if a.raw != b.raw {
		// Only absolute paths are independent of the declaring module.
		// Even a bare head can name a local module rather than a crate.
		return equal && a.absoluteOnly() && b.absoluteOnly()
	}
	// The parser records uses in source order. Compare only shared slots.
	for len(a.uses) > 0 && len(b.uses) > 0 {
		x, y := a.uses[0], b.uses[0]
		if x.start == y.start && x.path != y.path && (sameFile || x.absolute() && y.absolute()) {
			return false
		}
		if x.start <= y.start {
			a.uses = a.uses[1:]
		}
		if y.start <= x.start {
			b.uses = b.uses[1:]
		}
	}
	return true
}

func (u importUse) absolute() bool {
	return strings.HasPrefix(u.path, "::")
}

func (t typeSource) absoluteOnly() bool {
	for _, u := range t.uses {
		if !u.absolute() {
			return false
		}
	}
	return true
}

func (t typeSource) expanded() string {
	var b strings.Builder
	pos := 0
	for _, u := range t.uses {
		b.WriteString(t.raw[pos:u.start])
		path := u.path
		for {
			head, rest, more := strings.Cut(path, "::")
			b.WriteString(head)
			if !more {
				break
			}
			if head != "" { // absolute paths start with ::
				b.WriteByte(0)
			}
			b.WriteString("::\x00")
			path = rest
		}
		pos = u.end
	}
	b.WriteString(t.raw[pos:])
	return b.String()
}

// Parse returns ordered explicit parameter types, or false when the signature
// does not describe one complete Rust function declaration. foreign identifies
// declarations whose enclosing extern block is not part of the stored text.
func Parse(signature string, foreign bool) (Shape, bool) {
	return ParseWithImports(signature, foreign, nil)
}

// parseRustDeclaration finds the single function declaration in a stored
// signature spelling ("fn f(x: u8) -> T"). It returns the declaration
// node over src (valid until close is called) and the import map with
// the declaration's own type parameters unshadowed. Comments anywhere
// are accepted; anything beyond the one declaration (other than the
// terminator appended here) is rejected.
func parseRustDeclaration(signature string, imports map[string]string) (*sitter.Node, []byte, map[string]string, func(), bool) {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return nil, nil, nil, nil, false
	}
	// The index stores declarations without a body or semicolon. Terminate
	// them as function_signature_items. A newline ends any trailing // comment.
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
		case "line_comment", "block_comment":
		case "attribute_item":
			if fn != nil {
				return fail()
			}
		case "empty_statement":
			// If the input already contained a body or terminator, only
			// the semicolon we appended may follow the declaration.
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

// ParseWithImports expands explicit use bindings in comparison keys only.
// imports maps each unambiguous local name to its Rust source path.
func ParseWithImports(signature string, foreign bool, imports map[string]string) (Shape, bool) {
	fn, src, effective, closeTree, ok := parseRustDeclaration(signature, imports)
	if !ok {
		return Shape{}, false
	}
	defer closeTree()
	imports = effective
	sig := strings.TrimSpace(signature)
	var lifetimes inputLifetimes
	hasLifetimes := strings.Contains(sig, "'")
	if hasLifetimes {
		lifetimes.bind(fn, src)
	}
	params := fn.ChildByFieldName("parameters")
	var shape Shape
	for i := 0; i < int(params.ChildCount()); i++ {
		decl := params.Child(i)
		kind := decl.Type()
		switch kind {
		case "(", ")", ",", "line_comment", "block_comment":
			continue
		}
		if shape.Variadic {
			return Shape{}, false // ... must be the final argument
		}
		switch kind {
		case "self_parameter":
			lifetimes.constrain(decl, src)
			continue
		case "attribute_item":
			continue
		case "variadic_parameter":
			shape.Variadic = true
			continue
		case "parameter":
			_, typ := Binding(decl)
			if typ == nil {
				lifetimes.constrain(decl, src)
				continue // self: Type
			}
			decl = typ
		}
		// Type-only arguments in trait signatures are themselves type nodes.
		text := decl.Content(src)
		key := text
		if decl.ChildCount() != 0 || (imports[text] != "" && decl.Type() == "type_identifier") {
			var b strings.Builder
			var uses []importUse
			if hasLifetimes {
				lifetimes.writeTokens(&b, decl, src, imports, &uses)
			} else {
				writeTypeTokens(&b, decl, src, imports, &uses)
			}
			key = b.String()
			if len(uses) != 0 {
				original := typeSource{raw: key, uses: uses}
				if shape.sources == nil {
					shape.sources = make(map[int]typeSource)
				}
				shape.sources[len(shape.Keys)] = original
				key = original.expanded()
			}
		}
		shape.Types = append(shape.Types, text)
		shape.Keys = append(shape.Keys, key)
	}
	shape.Return = returnShape(fn.ChildByFieldName("return_type"), src, imports)
	for i := range fn.ChildCount() {
		if mods := fn.Child(int(i)); mods != nil && mods.Type() == "function_modifiers" {
			for _, word := range strings.Fields(mods.Content(src)) {
				if word == "async" {
					shape.Return.Async = true
				}
			}
			break
		}
	}
	// Older indexes used this exact spelling as a placeholder, regardless
	// of the real arity. A foreign declaration supplies independent evidence.
	if shape.Variadic && len(shape.Types) == 0 && !foreign && sig == "fn "+fn.ChildByFieldName("name").Content(src)+"(...)" {
		return Shape{}, false
	}
	shape.constraints = lifetimes.constraints
	return shape, true
}

// The proposed signature may introduce its own type parameters. Do not
// mutate the map shared between the indexed and proposed signatures.
func unshadowedImports(imports map[string]string, params *sitter.Node, src []byte) map[string]string {
	if params == nil {
		return imports
	}
	cloned := false
	for param := range params.NamedChildren() {
		name := param.ChildByFieldName("name")
		if name == nil || name.Type() != "type_identifier" {
			continue
		}
		shadow := name.Content(src)
		for local, path := range imports {
			head, _, _ := strings.Cut(path, "::")
			if local != shadow && strings.TrimSpace(head) != shadow {
				continue
			}
			if !cloned {
				imports = maps.Clone(imports)
				cloned = true
			}
			delete(imports, local)
		}
	}
	return imports
}

// Only the head of a type path can name an import. In particular neither
// other::Item nor Iterator<Item = T> looks up Item in the module scope.
func typePathHead(n *sitter.Node) bool {
	parent := n.Parent()
	switch parent.Type() {
	case "scoped_type_identifier", "scoped_identifier":
		return n.Equal(parent.ChildByFieldName("path"))
	case "type_binding":
		return !n.Equal(parent.ChildByFieldName("name"))
	}
	return n.Type() == "type_identifier"
}

// writeTypeTokens preserves literal lifetime tokens outside input binding.
func writeTypeTokens(b *strings.Builder, n *sitter.Node, src []byte, imports map[string]string, uses *[]importUse) {
	(*inputLifetimes)(nil).writeTokens(b, n, src, imports, uses)
}

func (lifetimes *inputLifetimes) writeTokens(b *strings.Builder, n *sitter.Node, src []byte, imports map[string]string, uses *[]importUse) {
	kind := n.Type()
	if lifetimes != nil && kind == "reference_type" {
		lifetimes.slot++ // count elided borrows too, including nested references
	}
	switch kind {
	case "lifetime":
		name := n.Content(src)
		if lifetimes != nil && name != "'static" {
			switch n.Parent().Type() {
			case "reference_type":
				lifetimes.record(name)
				return
			case "type_arguments", "bounded_type", "trait_bounds":
				lifetimes.slot++
				lifetimes.record(name)
				b.WriteString("\x00'_") // preserve the argument or bound slot
				return
			}
		}
	case "line_comment", "block_comment":
		return
	case "token_tree", "string_literal", "raw_string_literal":
		// Macro token spacing and literal contents can be significant.
	default:
		if count := int(n.ChildCount()); count != 0 {
			for i := 0; i < count; i++ {
				lifetimes.writeTokens(b, n.Child(i), src, imports, uses)
			}
			return
		}
	}
	if b.Len() != 0 {
		b.WriteByte(0) // distinguish adjacent tokens from one combined token
	}
	text := src[n.StartByte():n.EndByte()]
	if path := imports[string(text)]; path != "" && typePathHead(n) {
		*uses = append(*uses, importUse{
			start: b.Len(), end: b.Len() + len(text), path: strings.ReplaceAll(path, " ", ""),
		})
	}
	b.Write(text)
}
