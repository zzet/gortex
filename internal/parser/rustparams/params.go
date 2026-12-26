// Package rustparams reads Rust function arguments from the declaration grammar.
package rustparams

import (
	"maps"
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

// ParseWithImports expands explicit use bindings in comparison keys only.
// imports maps each unambiguous local name to its Rust source path.
func ParseWithImports(signature string, foreign bool, imports map[string]string) (Shape, bool) {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return Shape{}, false
	}
	// The index stores declarations without a body or semicolon. Terminate
	// them as function_signature_items. A newline ends any trailing // comment.
	src := append([]byte(sig), '\n', ';')
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return Shape{}, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return Shape{}, false
	}
	var fn *sitter.Node
	for item := range root.NamedChildren() {
		switch item.Type() {
		case "line_comment", "block_comment":
		case "attribute_item":
			if fn != nil {
				return Shape{}, false
			}
		case "empty_statement":
			// If the input already contained a body or terminator, only
			// the semicolon we appended may follow the declaration.
			if int(item.StartByte()) != len(src)-1 {
				return Shape{}, false
			}
		case "function_item", "function_signature_item":
			if fn != nil {
				return Shape{}, false
			}
			fn = item
		default:
			return Shape{}, false
		}
	}
	if fn == nil {
		return Shape{}, false
	}
	if len(imports) != 0 {
		imports = unshadowedImports(imports, fn.ChildByFieldName("type_parameters"), src)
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
		case "self_parameter", "attribute_item":
			continue
		case "variadic_parameter":
			shape.Variadic = true
			continue
		case "parameter":
			_, typ := Binding(decl)
			if typ == nil {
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
			writeTypeTokens(&b, decl, src, imports, &uses)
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
	// Older indexes used this exact spelling as a placeholder, regardless
	// of the real arity. A foreign declaration supplies independent evidence.
	if shape.Variadic && len(shape.Types) == 0 && !foreign && sig == "fn "+fn.ChildByFieldName("name").Content(src)+"(...)" {
		return Shape{}, false
	}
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

func writeTypeTokens(b *strings.Builder, n *sitter.Node, src []byte, imports map[string]string, uses *[]importUse) {
	switch n.Type() {
	case "line_comment", "block_comment":
		return
	case "token_tree", "string_literal", "raw_string_literal":
		// Macro token spacing and literal contents can be significant.
	default:
		if count := int(n.ChildCount()); count != 0 {
			for i := 0; i < count; i++ {
				writeTypeTokens(b, n.Child(i), src, imports, uses)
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
