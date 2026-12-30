package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// rustInnerExpr returns the single expression inside a wrapper node
// (*x, &x, (x), x?).
func rustInnerExpr(node *sitter.Node) *sitter.Node {
	if node == nil {
		return nil
	}
	if node.NamedChildCount() > 0 {
		return node.NamedChild(0)
	}
	return node.Child(0)
}

func rustStripExpr(node *sitter.Node) *sitter.Node {
	for node != nil {
		switch node.Type() {
		case "pointer_expression", "reference_expression", "parenthesized_expression", "try_expression":
			node = rustInnerExpr(node)
		case "unary_expression":
			// `*self` derefs parse as unary_expression; only the *
			// operator is transparent for receiver purposes.
			if !rustHasToken(node, "*") {
				return node
			}
			node = rustInnerExpr(node)
		default:
			return node
		}
	}
	return node
}

func rustHasToken(node *sitter.Node, tok string) bool {
	for i := 0; i < int(node.ChildCount()); i++ {
		if c := node.Child(i); c != nil && c.Type() == tok {
			return true
		}
	}
	return false
}

func rustMatchScrutinee(arm *sitter.Node) *sitter.Node {
	// Arms sit in a match_block under match_expression; climb to it.
	for n := arm; n != nil; n = n.Parent() {
		if n.Type() == "match_expression" {
			if v := n.ChildByFieldName("value"); v != nil {
				return v
			}
			for i := 0; i < int(n.NamedChildCount()); i++ {
				if c := n.NamedChild(i); c != nil && c.Type() != "match_block" {
					return c
				}
			}
			return nil
		}
		if n.Type() == "function_item" || n.Type() == "closure_expression" {
			return nil
		}
	}
	return nil
}

func rustLetValue(cond *sitter.Node, src []byte) *sitter.Node {
	if cond == nil {
		return nil
	}
	if v := cond.ChildByFieldName("value"); v != nil {
		return v
	}
	// let_condition children: "let", pattern, "=", value.
	for i := 0; i < int(cond.ChildCount()); i++ {
		c := cond.Child(i)
		if c != nil && c.Type() == "=" && c.Content(src) == "=" && i+1 < int(cond.ChildCount()) {
			return cond.Child(i + 1)
		}
	}
	return nil
}

// rustAddUnwrapMarker appends the try/pattern unwrap marker to the last
// chain token ("a.b" -> "a.b?", "foo()" -> "foo()?").
func rustAddUnwrapMarker(chain string) string {
	if chain == "" || strings.HasSuffix(chain, "?") {
		return chain
	}
	return chain + "?"
}

// exprChainAt returns a resolver chain for an expression used as a pattern
// scrutinee/value, plus the node at which its root binding must be looked up.
func (b rustReceiverBindings) exprChainAt(value *sitter.Node) (string, *sitter.Node) {
	node := rustStripExpr(value)
	if node == nil {
		return "", value
	}
	if node.Type() == "identifier" {
		if _, chain, at := b.lookup(node, node.Content(b.src)); chain != "" {
			return chain, at
		}
		return node.Content(b.src), node
	}
	if node.Type() == "self" {
		return "self", node
	}
	return rustScopedCallChain(value, b.src), value
}

// patternBinding resolves a binding introduced by a pattern over value:
// a variant struct field, a Some/Ok payload, or the value itself. The
// pattern node is parsed AST, so the variant/field names are declarations
// in source, not guesses from receiver text.
func (b rustReceiverBindings) patternBinding(site, pattern, value *sitter.Node, name string) (typ, chain string, at *sitter.Node, ok bool) {
	if pattern == nil || value == nil {
		return "", "", site, false
	}
	// Match arms wrap the real pattern in a match_pattern node.
	if pattern.Type() == "match_pattern" && pattern.NamedChildCount() >= 1 {
		pattern = pattern.NamedChild(0)
	}
	if _, variant, field, found := rustStructPatternField(pattern, name, b.src); found {
		c, atNode := b.exprChainAt(value)
		if c == "" {
			return "", "", site, false
		}
		token := field + "#field"
		if variant != "" {
			token += ":" + variant
		}
		return "", c + "." + token, atNode, true
	}
	if wrap, found := rustWrapperPatternBinding(pattern, name, b.src); found {
		if node := rustStripExpr(value); node != nil && node.Type() == "identifier" {
			if raw := b.rawTypeOfIdent(node, node.Content(b.src)); raw != "" {
				if inner := rustWrapperInnerType(raw, wrap); inner != "" {
					if t := rustReceiverType(inner); t != "" {
						return t, "", value, true
					}
				}
			}
			return "", "", site, false
		}
		c, atNode := b.exprChainAt(value)
		if c == "" {
			return "", "", site, false
		}
		return "", rustAddUnwrapMarker(c), atNode, true
	}
	if pattern.Type() == "identifier" && pattern.Content(b.src) == name {
		if node := rustStripExpr(value); node != nil && node.Type() == "identifier" {
			// Use the same lookup for the type and the initializer chain.
			// Looking up each separately doubles the work at each nested pattern.
			id := node.Content(b.src)
			t, previous, root := b.lookup(node, id)
			if t != "" {
				return t, "", value, true
			}
			if previous != "" {
				return "", previous, root, true
			}
			return "", id, node, true
		}
		c, atNode := b.exprChainAt(value)
		if c != "" {
			return "", c, atNode, true
		}
	}
	return "", "", site, false
}

// rustWrapperInnerType extracts the payload type of a Some/Ok pattern from
// a declared Option<T>/Result<T, E> type text.
func rustWrapperInnerType(raw, wrap string) string {
	base := rustBaseTypeOf(raw)
	args := rustTypeGenericArgs(raw)
	switch {
	case wrap == "Some" && base == "Option" && len(args) == 1:
		return args[0]
	case wrap == "Ok" && base == "Result" && len(args) >= 1:
		return args[0]
	}
	return ""
}

func rustBaseTypeOf(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "&mut ")
	s = strings.TrimPrefix(s, "&")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "'") {
		if i := strings.IndexAny(s, " \t"); i >= 0 {
			s = strings.TrimSpace(s[i:])
			s = strings.TrimPrefix(s, "mut ")
			s = strings.TrimSpace(s)
		}
	}
	if i := strings.Index(s, "<"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if i := strings.LastIndex(s, "::"); i >= 0 {
		s = s[i+2:]
	}
	return strings.TrimSpace(s)
}

// rustTypeGenericArgs splits the top-level arguments of the first <...>
// in a type text, respecting nested generics and brackets.
func rustTypeGenericArgs(raw string) []string {
	start := strings.Index(raw, "<")
	if start < 0 {
		return nil
	}
	depth := 0
	for i := start; i < len(raw); i++ {
		switch raw[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return rustSplitTopLevel(raw[start+1:i], ',')
			}
		}
	}
	return nil
}

// rustStructPatternField finds a struct-pattern binding for name, its
// variant, and the declared field it binds. Handles both
// `field: ref name` and shorthand `ref name` / `name` forms from their
// AST shapes.
func rustStructPatternField(pattern *sitter.Node, name string, src []byte) (enumName, variant, field string, ok bool) {
	sp := rustFindNodeType(pattern, "struct_pattern", 4)
	if sp == nil {
		return "", "", "", false
	}
	if t := sp.ChildByFieldName("type"); t != nil {
		text := strings.Join(strings.Fields(t.Content(src)), "")
		segs := strings.Split(text, "::")
		if len(segs) >= 2 {
			enumName = segs[len(segs)-2]
			variant = segs[len(segs)-1]
		} else if len(segs) == 1 && segs[0] != "" {
			variant = segs[0]
		}
	}
	// Grammar shape: struct_pattern children are field_pattern nodes,
	// each with a "name" (field_identifier or shorthand) and an optional
	// "pattern" subpattern that does the binding.
	fields := map[string]bool{}
	for child := range sp.NamedChildren() {
		if child == nil || child.Type() != "field_pattern" {
			continue
		}
		nameNode := child.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		binds := false
		if sub := child.ChildByFieldName("pattern"); sub != nil {
			binds = rustPatternBinds(sub, name, src)
		} else if nameNode.Content(src) == name {
			// Shorthand forms (`err`, `ref err`): no subpattern, the
			// name node itself is the binding.
			binds = true
		}
		if binds {
			fields[nameNode.Content(src)] = true
		}
	}
	if len(fields) == 0 {
		// Fallback for shorthand shapes the field_pattern walk misses
		// (e.g. `ref err` spelling the name node differently): any
		// binding identifier under a field_pattern names its field.
		var walkFn func(n *sitter.Node, depth int)
		walkFn = func(n *sitter.Node, depth int) {
			if n == nil || depth > 8 {
				return
			}
			if (n.Type() == "identifier" || n.Type() == "shorthand_field_identifier") && n.Content(src) == name {
				for p := n.Parent(); p != nil && p != sp; p = p.Parent() {
					if p.Type() == "field_pattern" {
						if nn := p.ChildByFieldName("name"); nn != nil {
							fields[nn.Content(src)] = true
						}
						break
					}
				}
			}
			for i := 0; i < int(n.ChildCount()); i++ {
				walkFn(n.Child(i), depth+1)
			}
		}
		walkFn(sp, 0)
	}
	if len(fields) != 1 {
		return "", "", "", false
	}
	for f := range fields {
		field = f
	}
	return enumName, variant, field, true
}

func rustFindNodeType(n *sitter.Node, typ string, depth int) *sitter.Node {
	if n == nil || depth < 0 {
		return nil
	}
	if n.Type() == typ {
		return n
	}
	for i := 0; i < int(n.ChildCount()); i++ {
		if hit := rustFindNodeType(n.Child(i), typ, depth-1); hit != nil {
			return hit
		}
	}
	return nil
}

// rustWrapperPatternBinding reports Some/Ok when pattern directly binds
// name as the sole payload of that variant constructor.
func rustWrapperPatternBinding(pattern *sitter.Node, name string, src []byte) (string, bool) {
	var found string
	var walk func(n *sitter.Node, depth int)
	walk = func(n *sitter.Node, depth int) {
		if n == nil || depth > 4 || found != "" {
			return
		}
		// Some(x)/Ok(x) parse as tuple_struct_pattern (type + payload
		// patterns as named children); tuple_pattern is kept for shapes
		// that carry an explicit type child.
		if n.Type() == "tuple_struct_pattern" || n.Type() == "tuple_pattern" {
			if t := n.ChildByFieldName("type"); t != nil {
				wrap := rustLastPathSegment(strings.Join(strings.Fields(t.Content(src)), ""))
				if wrap == "Some" || wrap == "Ok" {
					for child := range n.NamedChildren() {
						if child != nil && !child.Equal(t) && child.Type() == "identifier" && child.Content(src) == name {
							found = wrap
							return
						}
					}
				}
			}
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i), depth+1)
		}
	}
	walk(pattern, 0)
	return found, found != ""
}

// rawTypeOfIdent returns the verbatim declared type of a parameter or an
// explicitly annotated local, or "" when no declaration proves one.
func (b rustReceiverBindings) rawTypeOfIdent(node *sitter.Node, name string) string {
	for n := node; n != nil; n = n.Parent() {
		switch n.Type() {
		case "block":
			bindings := b.locals[rustReceiverKey{n.StartByte(), name}]
			for i := len(bindings) - 1; i >= 0; i-- {
				l := bindings[i]
				if l.decl.EndByte() > node.StartByte() {
					continue
				}
				if l.typeRaw != "" {
					return l.typeRaw
				}
				return ""
			}
		case "function_item", "function_signature_item":
			if params := n.ChildByFieldName("parameters"); params != nil {
				for i := 0; i < int(params.NamedChildCount()); i++ {
					p := params.NamedChild(i)
					if p == nil || p.Type() != "parameter" {
						continue
					}
					pat, ty := p.ChildByFieldName("pattern"), p.ChildByFieldName("type")
					if pat != nil && ty != nil && pat.Content(b.src) == name {
						return ty.Content(b.src)
					}
				}
			}
			return ""
		case "closure_expression":
			if params := n.ChildByFieldName("parameters"); params != nil && containsRustIdentifier(params.Content(b.src), name) {
				return ""
			}
		}
	}
	return ""
}

// forElementReceiverType types a for-loop binding from the declared type
// of the iterated collection: `for p in &pats`, `pats.iter()`, and
// `pats.iter().enumerate()` with a tuple pattern (row: pats is &[Glob]).
func (b rustReceiverBindings) forElementReceiverType(site, forNode *sitter.Node, name string) string {
	pattern := forNode.ChildByFieldName("pattern")
	iter := forNode.ChildByFieldName("value")
	if pattern == nil || iter == nil {
		return ""
	}
	item, ok := b.iterItemRawType(iter, 0)
	if !ok || item == "" {
		return ""
	}
	if pattern.Type() == "tuple_pattern" {
		idx := -1
		pi := 0
		for i := 0; i < int(pattern.ChildCount()); i++ {
			c := pattern.Child(i)
			if c == nil || (c.Type() != "identifier" && c.Type() != "tuple_pattern" && c.Type() != "struct_pattern" && !strings.Contains(c.Type(), "pattern")) {
				continue
			}
			if c.Content(b.src) == name && (c.Type() == "identifier" || rustPatternBinds(c, name, b.src) && c.Type() != "tuple_pattern") {
				idx = pi
			}
			pi++
		}
		elems := rustTupleElems(item)
		if idx < 0 || idx >= len(elems) {
			return ""
		}
		return rustReceiverType(elems[idx])
	}
	if strings.HasPrefix(strings.TrimSpace(item), "(") {
		return ""
	}
	return rustReceiverType(item)
}

func rustTupleElems(raw string) []string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "(") || !strings.HasSuffix(s, ")") {
		return nil
	}
	return rustSplitTopLevel(s[1:len(s)-1], ',')
}

// iterItemRawType returns the raw type of one item yielded by expr. Depth
// bounds nested iter/enumerate adapters.
func (b rustReceiverBindings) iterItemRawType(expr *sitter.Node, depth int) (string, bool) {
	if expr == nil || depth > 4 {
		return "", false
	}
	node := rustStripExpr(expr)
	switch node.Type() {
	case "identifier":
		raw := b.rawTypeOfIdent(node, node.Content(b.src))
		if raw == "" {
			return "", false
		}
		return rustCollectionItemRaw(raw)
	case "call_expression":
		fn := node.ChildByFieldName("function")
		if fn == nil || fn.Type() != "field_expression" {
			return "", false
		}
		method := fn.ChildByFieldName("field")
		recv := fn.ChildByFieldName("value")
		if method == nil || recv == nil {
			return "", false
		}
		switch method.Content(b.src) {
		case "iter":
			raw, ok := b.collectionRawType(recv, depth)
			if !ok {
				return "", false
			}
			elem, refd, ok := rustCollectionElemRaw(raw)
			if !ok {
				return "", false
			}
			_ = refd
			return "&" + elem, true
		case "into_iter":
			raw, ok := b.collectionRawType(recv, depth)
			if !ok {
				return "", false
			}
			return rustCollectionItemRaw(raw)
		case "enumerate":
			item, ok := b.iterItemRawType(recv, depth+1)
			if !ok {
				return "", false
			}
			return "(usize, " + item + ")", true
		}
	}
	return "", false
}

// collectionRawType returns the declared raw type of a collection
// expression rooted at an identifier (parameters and annotated locals).
func (b rustReceiverBindings) collectionRawType(expr *sitter.Node, depth int) (string, bool) {
	node := rustStripExpr(expr)
	if node == nil || node.Type() != "identifier" {
		return "", false
	}
	raw := b.rawTypeOfIdent(node, node.Content(b.src))
	return raw, raw != ""
}

// rustCollectionItemRaw is the item type when iterating a declared
// collection type directly: &[T]/Vec<T> by ref yield &T, owned yield T,
// maps yield key/value pairs.
func rustCollectionItemRaw(raw string) (string, bool) {
	elem, refd, ok := rustCollectionElemRaw(raw)
	if !ok {
		return "", false
	}
	if refd {
		return "&" + elem, true
	}
	return elem, true
}

// rustCollectionElemRaw extracts the element type from a declared slice,
// array, Vec, boxed slice, or map-pair type text. For maps the element
// is returned in tuple form "(K, V)".
func rustCollectionElemRaw(raw string) (elem string, byRef bool, ok bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "&") {
		byRef = true
		s = strings.TrimSpace(s[1:])
		s = strings.TrimPrefix(s, "mut ")
		if strings.HasPrefix(s, "'") {
			if i := strings.IndexAny(s, " \t"); i >= 0 {
				s = strings.TrimSpace(s[i:])
				s = strings.TrimPrefix(s, "mut ")
			}
		}
	}
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 {
			return "", false, false
		}
		inner := s[1:end]
		if i := strings.Index(inner, ";"); i >= 0 {
			inner = inner[:i]
		}
		return strings.TrimSpace(inner), byRef, true
	}
	args := rustTypeGenericArgs(s)
	switch rustBaseTypeOf(s) {
	case "Vec", "VecDeque", "HashSet", "BTreeSet", "LinkedList":
		if len(args) == 1 {
			return args[0], byRef, true
		}
	case "Box":
		if len(args) == 1 {
			e, r, ok2 := rustCollectionElemRaw(args[0])
			return e, byRef || r, ok2
		}
	case "HashMap", "BTreeMap":
		if len(args) >= 2 {
			prefix := ""
			if byRef {
				prefix = "&"
			}
			return "(" + prefix + args[0] + ", " + prefix + args[1] + ")", false, true
		}
	}
	return "", false, false
}
