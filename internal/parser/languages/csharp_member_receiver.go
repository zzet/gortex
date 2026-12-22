package languages

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Member-access receivers that name the enclosing type's own state.
//
// `_db.Orders` inside a method of a class that declares `AppDbContext _db`
// had no receiver evidence: the access ladder knew typed locals, known
// type names and chains, but not the field declared a few lines up. The
// read then bound by member name alone, or - as an inner link of
// `_db.Orders.Find(id)` - was not emitted at all, so find_usages on the
// property missed its most common reader, the injected-context shape.
//
// The step below types a receiver that is a bare identifier or `this.N`
// from what the enclosing type declares in this file: a field, constant
// or property, a positional record property, or a primary-constructor
// parameter. A wrong type here is worse than none - the resolver binds a
// stamped read at high confidence - so the step answers only where one
// file can prove the name means the member:
//
//   - For a bare receiver, nothing in the member may introduce the name.
//     The member's own syntax is read for that, not a scope index: every
//     spelling of the name must sit where a simple name can only be used
//     (csharpPlainUse). Anything else - a declaration form, or syntax this
//     code does not know - leaves the site to the ladder it had before.
//   - A member comes before a type of the same name.
//   - A primary-constructor parameter counts in method bodies only where
//     no member this file cannot see may hide it.
//   - A type whose ID two declarations share is not consulted, and a file
//     whose text or tree may not mean what this code reads from it gets
//     no answer at all (csharpMemberReceiversAllowed).
//
// Inherited members, other partial parts and an outer type's members stay
// with the ladder that existed before.

// csharpOwnMembers is what one type declaration says about the simple
// names its own body can be asked for.
type csharpOwnMembers struct {
	// members maps each declared member name to the receiver type its
	// declaration yields. The empty string is a declared name that gives
	// no type: a method, an event, a declined type shape, or a name
	// declared more than once.
	members map[string]string
	// primary maps the primary-constructor parameters of a class or
	// struct to their receiver types. A record's parameters are positional
	// properties and live in members.
	primary map[string]string
	// nested holds the names of the nested types. A type cannot declare a
	// nested type and another member under one name, so these are not
	// members; they hide a primary-constructor parameter of that name
	// everywhere but in initializers.
	nested map[string]bool
	// primaryOutsideInit reports whether a primary-constructor parameter
	// is still the meaning of its name outside initializers: no base
	// class and no other partial part can declare a member that hides it.
	primaryOutsideInit bool
}

// csharpMemberReceiversAllowed is the one file-level answer: whether the
// source and its tree can be trusted to mean what this code reads from
// them, so that a member may type a receiver at all. It refuses
//
//   - a tree with an error or a missing node: recovery can drop the very
//     declaration that hides a member;
//   - text the language reads differently from this code: a formatting
//     character (dropped when identifiers are compared), written out or
//     escaped, and any white space or line break other than space, tab, LF
//     and CRLF (a comment may end where the grammar does not see it);
//   - a conditional-compilation directive: a declaration under a dead
//     branch still parses, one under a live branch may sit where the
//     member index does not look.
//
// A leading byte-order mark is not part of the text.
//
// The indexer blanks conditional directive lines in .cs files and marks
// each leading #, even in comments and verbatim strings. Raw extraction
// judges directive-shaped lines by the tree. A user's lone form feed on
// a line of spaces and tabs also reads as a mark outside Razor. A mark
// disables the member step and reads as a space for all other extraction.
func csharpMemberReceiversAllowed(root *sitter.Node, src []byte) bool {
	if root.HasError() {
		return false
	}
	unusual, conditionalLine := csharpScanText(bytes.TrimPrefix(src, []byte("\xEF\xBB\xBF")))
	if unusual {
		return false
	}
	if !conditionalLine {
		return true
	}
	// The line may sit in a comment or a string; the tree knows.
	directive := false
	walkNodes(root, func(n *sitter.Node) {
		if t := n.Type(); strings.HasPrefix(t, "preproc_if") || strings.HasPrefix(t, "preproc_el") {
			directive = true
		}
	})
	return !directive
}

// CSharpBlankedDirectiveMark replaces the leading # when the indexer
// blanks a conditional directive line. The extractor skips member-based
// receiver typing for the file and reads each mark as a space.
const CSharpBlankedDirectiveMark = '\f'

// csharpUnmarkDirectives replaces a lone form feed on a line of spaces
// and tabs. Other form feeds belong to the source, including one between
// # and a directive name, and reach csharpScanText unchanged.
// A lone form feed line of the source inside a string, comment or type also
// becomes a space in captured metadata.
func csharpUnmarkDirectives(src []byte) (out []byte, marked bool) {
	if bytes.IndexByte(src, CSharpBlankedDirectiveMark) < 0 {
		return src, false
	}
	out = src
	offset := 0
	for line := range bytes.Lines(src) {
		if token := bytes.Trim(line, " \t\n"); len(token) == 1 && token[0] == CSharpBlankedDirectiveMark {
			if !marked {
				out = bytes.Clone(src)
				marked = true
			}
			out[offset+bytes.IndexByte(line, CSharpBlankedDirectiveMark)] = ' '
		}
		offset += len(line)
	}
	return out, marked
}

// csharpScanStops marks the bytes csharpScanText has to look at; every
// other byte of a source is skipped by one table lookup.
var csharpScanStops = func() (stops [256]bool) {
	for _, c := range []byte{'\r', '\v', CSharpBlankedDirectiveMark, '\\', '#'} {
		stops[c] = true
	}
	for c := utf8.RuneSelf; c < len(stops); c++ {
		stops[c] = true
	}
	return stops
}()

// csharpScanText reads src once for the two things the text alone can
// say. unusual: a formatting character (category Cf), as the character
// itself or as a `\uXXXX` / `\UXXXXXXXX` escape, or white space or a line
// break other than space, tab, LF and CRLF - a lone CR, VT, FF, NEL, the
// line and paragraph separators, a no-break or any other Unicode space.
// conditionalLine: a line that starts a conditional-compilation branch -
// blanks, `#`, blanks, `if`, `elif` or `else`.
func csharpScanText(src []byte) (unusual, conditionalLine bool) {
	for i := 0; i < len(src); i++ {
		c := src[i]
		if !csharpScanStops[c] {
			continue
		}
		switch {
		case c == '\r':
			if i+1 >= len(src) || src[i+1] != '\n' {
				return true, conditionalLine
			}
		case c == '\v' || c == CSharpBlankedDirectiveMark:
			return true, conditionalLine
		case c == '#':
			// Only blanks may stand between the line's start and the hash.
			start := i
			for start > 0 && (src[start-1] == ' ' || src[start-1] == '\t') {
				start--
			}
			if start > 0 && src[start-1] != '\n' {
				continue
			}
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t') {
				j++
			}
			rest := src[j:min(len(src), j+5)]
			for _, keyword := range []string{"if", "elif", "else"} {
				if after, ok := bytes.CutPrefix(rest, []byte(keyword)); ok && (len(after) == 0 || !csharpIsNameByte(after[0])) {
					conditionalLine = true
				}
			}
		case c == '\\' && i+1 < len(src) && (src[i+1] == 'u' || src[i+1] == 'U'):
			digits := 4
			if src[i+1] == 'U' {
				digits = 8
			}
			if end := i + 2 + digits; end <= len(src) {
				if v, err := strconv.ParseUint(string(src[i+2:end]), 16, 32); err == nil && unicode.Is(unicode.Cf, rune(v)) {
					return true, conditionalLine
				}
			}
		case c >= utf8.RuneSelf:
			r, size := utf8.DecodeRune(src[i:])
			if r == 0x85 || unicode.In(r, unicode.Cf, unicode.Zs, unicode.Zl, unicode.Zp) {
				return true, conditionalLine
			}
			i += size - 1
		}
	}
	return false, conditionalLine
}

// csharpIsNameByte reports whether c can continue an ASCII identifier.
func csharpIsNameByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// csharpMemberReceivers answers the receiver type of member accesses for
// one file. The node-derived sets are built on first use, each type
// declaration is indexed once and each member is read once, so a
// member-heavy file pays per site only the walk to its enclosing member.
type csharpMemberReceivers struct {
	src      []byte
	filePath string
	result   *parser.ExtractionResult
	aliases  map[string]bool
	// off withholds the step for the whole file
	// (csharpMemberReceiversAllowed).
	off bool

	duplicates map[string]bool
	decls      map[int]*csharpOwnMembers
	introduced map[int]map[string]bool
	heads      map[[2]uint32]*sitter.Node
}

// indexNodes records, once, which type IDs were declared more than once.
func (r *csharpMemberReceivers) indexNodes() {
	if r.decls != nil {
		return
	}
	r.decls = map[int]*csharpOwnMembers{}
	r.introduced = map[int]map[string]bool{}
	r.duplicates = map[string]bool{}
	for _, n := range r.result.Nodes {
		if n == nil || (n.Kind != graph.KindType && n.Kind != graph.KindInterface) {
			continue
		}
		if dup, _ := n.Meta["duplicate_decl"].(bool); dup {
			r.duplicates[n.ID] = true
		}
	}
}

// csharpAccessReceiver returns the receiver expression of an access.
func csharpAccessReceiver(a csharpDeferredAccess) *sitter.Node {
	if a.conditional {
		return a.node.ChildByFieldName("condition")
	}
	return a.node.ChildByFieldName("expression")
}

// receiverType decides the receiver type of one access whose receiver is
// a bare identifier or `this.N`. decided is false when the step has
// nothing to say and the caller's ladder applies unchanged.
func (r *csharpMemberReceivers) receiverType(a csharpDeferredAccess) (recvType string, decided bool) {
	recv := csharpAccessReceiver(a)
	if recv == nil || r.off {
		return "", false
	}
	var raw string
	switch recv.Type() {
	case "identifier":
		raw = recv.Content(r.src)
	case "member_access_expression":
		// `this.N` skips every local meaning of N: only the member can
		// answer, and when it cannot the site keeps what it had.
		nameNode := recv.ChildByFieldName("name")
		if csharpAccessKeyword(recv) != "this" || nameNode == nil {
			return "", false
		}
		raw = nameNode.Content(r.src)
	default:
		return "", false
	}
	name := csharpCanonBaseIdent(raw)
	r.indexNodes()
	member, decl := r.siteScope(recv)
	if decl == nil || csharpIsExcludedMember(member) {
		return "", false
	}
	own := r.ownMembers(decl)
	if own == nil {
		return "", false
	}
	if recv.Type() == "identifier" {
		recvType, decided = r.bareReceiverType(recv, member, own, raw, name)
	} else {
		recvType = own.members[name]
		decided = recvType != ""
	}
	// A plain access on T? may bind to Nullable<T> itself. Conditional
	// access looks up the member on T.
	typ, nullable := strings.CutSuffix(recvType, "?")
	if nullable && !a.conditional {
		switch csharpCanonBaseIdent(a.name) {
		case "Value", "HasValue", "GetValueOrDefault", "ToString", "Equals", "GetHashCode", "GetType":
			return "", true
		}
	}
	return typ, decided
}

// csharpEnclosingMember returns the member holding n: the child of its
// type's declaration list.
func csharpEnclosingMember(n *sitter.Node) *sitter.Node {
	member := n
	for p := n.Parent(); p != nil && p.Type() != "declaration_list"; p = p.Parent() {
		member = p
	}
	return member
}

// siteScope finds the enclosing member and type in one walk.
// Pattern operands that cannot read the instance have no such scope.
func (r *csharpMemberReceivers) siteScope(n *sitter.Node) (member, decl *sitter.Node) {
	member = n
	inMember := true
	for p := n.Parent(); p != nil && (inMember || decl == nil); p = p.Parent() {
		switch p.Type() {
		case "subpattern":
			// Only the path before the colon is a direct member access.
			// Its root belongs to the matched object.
			if member.Type() == "member_access_expression" {
				return nil, nil
			}
		case "constant_pattern", "relational_pattern":
			head := r.patternHead(p)
			if head == nil || (head.StartByte() <= n.StartByte() && n.EndByte() <= head.EndByte()) {
				return nil, nil
			}
		case "declaration_list":
			inMember = false
		case "class_declaration", "struct_declaration", "record_declaration", "interface_declaration":
			decl = p
		}
		if inMember {
			member = p
		}
	}
	return member, decl
}

// patternHead shares the leading operand walk across all sites in a pattern,
// including when a possible designation gives no head.
func (r *csharpMemberReceivers) patternHead(pattern *sitter.Node) *sitter.Node {
	key := [2]uint32{pattern.StartByte(), pattern.EndByte()}
	if head, ok := r.heads[key]; ok {
		return head
	}
	if r.heads == nil {
		r.heads = make(map[[2]uint32]*sitter.Node)
	}
	head := csharpPatternHead(pattern, r.src)
	r.heads[key] = head
	return head
}

// csharpPatternHead excludes the leading constant or type from instance
// reads and returns nil for a possible designation. Follow only the leading
// operand, since in null && a < b the comparison is a separate use.
func csharpPatternHead(pattern *sitter.Node, src []byte) *sitter.Node {
	for head := firstNonCommentNamedChild(pattern); head != nil; {
		switch head.Type() {
		case "binary_expression":
			if !csharpLogicalFold(head) {
				return nil
			}
			head = head.ChildByFieldName("left")
		case "conditional_expression", "conditional_access_expression":
			head = head.ChildByFieldName("condition")
		case "parenthesized_expression":
			head = firstNonCommentNamedChild(head)
		case "cast_expression":
			head = head.ChildByFieldName("value")
		case "invocation_expression":
			if fn := head.ChildByFieldName("function"); fn != nil && fn.Type() == "identifier" && fn.Content(src) == "nameof" {
				return fn
			}
			return nil
		case "default_expression":
			return head
		case "prefix_unary_expression":
			if operand := firstNonCommentNamedChild(head); operand != nil && strings.HasSuffix(operand.Type(), "_literal") {
				return head
			}
			return nil
		default:
			if strings.HasSuffix(head.Type(), "_literal") {
				return head
			}
			root := head
			for root != nil && root.Type() == "member_access_expression" {
				root = root.ChildByFieldName("expression")
			}
			if root != nil && (root.Type() == "identifier" || root.Type() == "generic_name" || root.Type() == "alias_qualified_name" ||
				(head.Type() == "member_access_expression" && root.Type() == "predefined_type")) {
				return head
			}
			return nil
		}
	}
	return nil
}

// csharpIsExcludedMember reports whether member is an indexer or an event
// with accessors. Their parameters mint no parameter node, and everything
// in their bodies is left as it was.
func csharpIsExcludedMember(member *sitter.Node) bool {
	t := member.Type()
	return t == "indexer_declaration" || t == "event_declaration"
}

// csharpInAccessorBody reports whether n sits in an accessor of property:
// an accessor declaration, or the expression body that is its getter. The
// property's attributes and initializer are outside.
func csharpInAccessorBody(n, property *sitter.Node) bool {
	for cur := n; cur != nil && !cur.Equal(property); cur = cur.Parent() {
		switch cur.Type() {
		case "accessor_declaration":
			return true
		case "arrow_expression_clause":
			if p := cur.Parent(); p != nil && p.Equal(property) {
				return true
			}
		}
	}
	return false
}

// bareReceiverType answers the receiver `N` when the enclosing type
// declares N and nothing in the member holding the site can introduce
// that name. Every other site is left to the caller's ladder.
func (r *csharpMemberReceivers) bareReceiverType(recv, member *sitter.Node, own *csharpOwnMembers, raw, name string) (string, bool) {
	// A pattern variable can parse as an anonymous operator token.
	if name == "and" || name == "or" {
		return "", false
	}
	if name == "value" || raw == "field" {
		// Contextual keywords of an accessor: the implicit parameter of a
		// setter, the synthesized backing field. In the other accessor,
		// or spelled `@field`, the same text is a member; the site alone
		// does not say which. `value` is left alone anywhere in a
		// property. A property's attributes and initializer
		// treat `field` as a plain name.
		if property := csharpEnclosingProperty(recv); property != nil &&
			(name == "value" || csharpInAccessorBody(recv, property)) {
			return "", false
		}
	}
	typ, isMember := own.members[name]
	primary, isPrimary := own.primary[name]
	if !isMember && !isPrimary {
		return "", false
	}
	if r.introducedInMember(member, name) {
		return "", false
	}
	switch {
	case isPrimary && csharpInMemberInitializer(recv):
		// Inside an initializer the primary-constructor parameter hides
		// a member of the same name; everywhere else the member wins.
		return primary, true
	case isMember:
		// A declared member is the answer even when it yields no type:
		// member lookup precedes type lookup, so a type-name guess would
		// name the wrong thing.
		return typ, true
	case own.primaryOutsideInit && !own.nested[name]:
		return primary, true
	}
	return "", false
}

// csharpEnclosingProperty returns the property containing n, including
// a property inside an extension block, or nil.
func csharpEnclosingProperty(n *sitter.Node) *sitter.Node {
	for cur := n.Parent(); cur != nil; cur = cur.Parent() {
		if cur.Type() == "property_declaration" {
			return cur
		}
	}
	return nil
}

// guessNamesTypeParameter reports whether guess, the evidence the caller's
// ladder found for a, is its type-name guess - the receiver's own spelling
// taken for a type of the file - while that spelling is a type parameter
// in scope, which is then not the type of that name. An answer from the
// type environment is no guess: a typed local, or a parameter, of that
// name is a value and keeps what the ladder said.
func (r *csharpMemberReceivers) guessNamesTypeParameter(a csharpDeferredAccess, guess string, tenv typeEnv, params map[string]bool) bool {
	if guess == "" || r.off {
		return false
	}
	recv := csharpAccessReceiver(a)
	if recv == nil || recv.Type() != "identifier" || recv.Content(r.src) != guess {
		return false
	}
	if _, typed := tenv[guess]; typed || params[guess] || csharpIsExcludedMember(csharpEnclosingMember(recv)) {
		return false
	}
	return csharpCanonTypeParamsAt(recv, r.src)[csharpCanonBaseIdent(guess)]
}

// csharpCanonTypeParamsAt returns the canonical names of the type
// parameters in scope at n: those of the enclosing methods, local
// functions and type declarations. Declarations are canonicalised here
// because a `class C<@T>` declares the T every use spells plainly.
func csharpCanonTypeParamsAt(n *sitter.Node, src []byte) map[string]bool {
	var out map[string]bool
	for p := n; p != nil; p = p.Parent() {
		switch p.Type() {
		case "method_declaration", "local_function_statement", "class_declaration",
			"struct_declaration", "record_declaration", "interface_declaration":
		default:
			continue
		}
		list := csharpFirstChildOfType(p, "type_parameter_list")
		for i, nc := 0, csharpNamedChildCount(list); i < nc; i++ {
			tp := list.NamedChild(i)
			if tp == nil || tp.Type() != "type_parameter" {
				continue
			}
			if id := csharpFirstChildOfType(tp, "identifier"); id != nil {
				if out == nil {
					out = map[string]bool{}
				}
				out[csharpCanonBaseIdent(id.Content(src))] = true
			}
		}
	}
	return out
}

// introducedInMember reports whether member - a method, constructor,
// property or field declaration, nested lambdas and local functions
// included - spells name anywhere a simple name could be introduced.
// Scope is deliberately not modelled: one such spelling anywhere in the
// member refuses every site of the name in it, so a binding form with an
// unusual extent (an out variable in a lock expression, a query's first
// source) cannot be misjudged. An unknown designation blocks every
// bare receiver in the member.
func (r *csharpMemberReceivers) introducedInMember(member *sitter.Node, name string) bool {
	key := int(member.StartByte())
	introduced, ok := r.introduced[key]
	if !ok {
		introduced = map[string]bool{}
		walkNodes(member, func(c *sitter.Node) {
			switch c.Type() {
			case "identifier":
				// A contextual keyword used as a name (`file`, `group`,
				// `var`) is an identifier too, with the keyword token as
				// its child.
				if csharpPlainUse(c) || csharpIsMemberOwnName(c, member) {
					return
				}
			case "implicit_parameter":
				// `x => ...`: the parameter is the node itself.
			case "foreach_statement":
				if c.ChildByFieldName("type") == nil && !csharpForeachTarget(c.ChildByFieldName("left"), r.src) {
					introduced[csharpUnknownDesignation] = true
				}
				return
			case "is_expression", "is_pattern_expression":
				// A generic pattern can split into comparisons: (p is A).B < T > db.
				p := c.Parent()
				for p.Type() == "member_access_expression" && c.Equal(p.ChildByFieldName("expression")) {
					c, p = p, p.Parent()
				}
				if p.Type() == "binary_expression" && c.Equal(p.ChildByFieldName("left")) && !csharpLogicalFold(p) {
					introduced[csharpUnknownDesignation] = true
				}
				return
			case "constant_pattern", "relational_pattern":
				if r.patternHead(c) == nil {
					introduced[csharpUnknownDesignation] = true
				}
				return
			case "invocation_expression", "recursive_pattern", "declaration_pattern", "var_pattern":
				if list := csharpVarDesignation(c, r.src); list != nil {
					csharpDesignate(list, r.src, introduced)
					return
				}
				// A positional pattern can parse as a call on (p is A).B.
				fn := c.ChildByFieldName("function")
				for fn != nil && fn.Type() == "member_access_expression" {
					fn = fn.ChildByFieldName("expression")
				}
				if fn != nil && (fn.Type() == "is_expression" || fn.Type() == "is_pattern_expression") {
					introduced[csharpUnknownDesignation] = true
				}
				return
			default:
				return
			}
			introduced[csharpCanonBaseIdent(c.Content(r.src))] = true
		})
		r.introduced[key] = introduced
	}
	return introduced[name] || introduced[csharpUnknownDesignation]
}

func csharpLogicalFold(n *sitter.Node) bool {
	op := n.ChildByFieldName("operator")
	return op != nil && slices.Contains([]string{"&&", "||", "==", "!=", "??"}, op.Type())
}

// csharpForeachTarget checks an untyped target for ambiguous declarations such as Other * db.
func csharpForeachTarget(n *sitter.Node, src []byte) bool {
	if n == nil {
		return false
	}
	switch n.Type() {
	case "identifier", "declaration_expression", "discard", "comment":
		return true
	case "argument", "tuple_expression":
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			if !csharpForeachTarget(n.NamedChild(i), src) {
				return false
			}
		}
		return true
	case "invocation_expression":
		return csharpVarDesignation(n, src) != nil
	}
	return false
}

// csharpPlainUse reports whether identifier n sits where a simple name
// can only be read, assigned or named as a type - never introduced. This
// is an allow-list: a position not listed here, unknown syntax included,
// counts as a possible declaration.
func csharpPlainUse(n *sitter.Node) bool {
	p := n.Parent()
	if p == nil {
		return false
	}
	is := func(field string) bool {
		c := p.ChildByFieldName(field)
		return c != nil && c.Equal(n)
	}
	// A type position names a type, not a variable.
	if is("type") || is("returns") {
		return true
	}
	switch p.Type() {
	case "member_access_expression", "member_binding_expression", "conditional_access_expression":
		// The receiver is a use; the name after the dot is no simple
		// name at all.
		return true
	case "argument", "binary_expression", "prefix_unary_expression", "postfix_unary_expression",
		"parenthesized_expression", "assignment_expression", "await_expression",
		"conditional_expression", "element_access_expression", "invocation_expression",
		"return_statement", "expression_statement", "arrow_expression_clause", "interpolation",
		"initializer_expression", "throw_statement", "throw_expression", "yield_statement",
		"if_statement", "while_statement", "do_statement", "switch_statement", "switch_expression",
		"lock_statement", "cast_expression", "as_expression", "checked_expression",
		"range_expression", "array_creation_expression", "implicit_array_creation_expression",
		"collection_expression",
		"type_argument_list", "nullable_type", "array_type", "generic_name", "qualified_name",
		"alias_qualified_name", "base_list", "object_creation_expression", "typeof_expression",
		"attribute", "type_parameter_constraint", "type_constraint":
		return true
	case "is_expression", "is_pattern_expression":
		return is("expression") || is("left")
	case "lambda_expression":
		return is("body")
	case "variable_declarator":
		return !is("name")
	case "foreach_statement":
		return is("right")
	}
	return false
}

// csharpVarDesignation finds positional var patterns and deconstructions.
// The grammar can parse `p is var (a,b)` as a call on an is-expression
// ending in var, even under `not` or `or`.
func csharpVarDesignation(n *sitter.Node, src []byte) *sitter.Node {
	switch n.Type() {
	case "recursive_pattern", "declaration_pattern":
		typ := n.ChildByFieldName("type")
		if typ == nil || !bytes.Equal(src[typ.StartByte():typ.EndByte()], []byte("var")) {
			return nil
		}
		if n.Type() == "recursive_pattern" {
			return csharpFirstChildOfType(n, "positional_pattern_clause")
		}
		fallthrough
	case "var_pattern":
		return csharpFirstChildOfType(n, "parenthesized_variable_designation")
	}
	fn := n.ChildByFieldName("function")
	if fn == nil {
		return nil
	}
	if fn.Type() == "identifier" && bytes.Equal(src[fn.StartByte():fn.EndByte()], []byte("var")) {
		// Treat var(...) in a deconstruction target as a designation,
		// even if a ref-returning method has that name.
		for child, p := n, n.Parent(); p != nil; child, p = p, p.Parent() {
			switch p.Type() {
			case "argument", "tuple_expression", "parenthesized_expression":
				continue
			case "assignment_expression", "foreach_statement":
				if child.Equal(p.ChildByFieldName("left")) {
					return n.ChildByFieldName("arguments")
				}
			}
			return nil
		}
		return nil
	}
	if fn.Type() != "is_expression" && fn.Type() != "is_pattern_expression" {
		return nil
	}
	for fn != nil {
		if fn.Type() == "implicit_type" {
			return n.ChildByFieldName("arguments")
		}
		nc := csharpNamedChildCount(fn)
		if nc == 0 {
			break
		}
		fn = fn.NamedChild(nc - 1)
	}
	return nil
}

// csharpUnknownDesignation marks a leaf that could introduce any name.
const csharpUnknownDesignation = ""

// csharpDesignate walks only the contents of a positional var designation.
// The grammar can present the same name as an argument, a constant pattern
// or a type pattern. An unrecognised leaf may introduce any name.
func csharpDesignate(list *sitter.Node, src []byte, introduced map[string]bool) {
	for i, nc := 0, csharpNamedChildCount(list); i < nc; i++ {
		c := list.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "comment", "discard":
			continue
		case "identifier", "implicit_type", "predefined_type":
			// Only a literal underscore is a discard. Escaped spellings bind a name.
			if raw := c.Content(src); raw != "_" {
				introduced[csharpCanonBaseIdent(raw)] = true
			}
		case "argument", "parenthesized_expression", "tuple_expression",
			"subpattern", "constant_pattern", "type_pattern", "parenthesized_pattern",
			"recursive_pattern", "positional_pattern_clause", "parenthesized_variable_designation":
			csharpDesignate(c, src, introduced)
		default:
			introduced[csharpUnknownDesignation] = true
		}
	}
}

// csharpIsMemberOwnName reports whether identifier n is the declared name
// of member itself - a method, property or event name, or a declarator of
// the field declaration: the member, not a binding inside it
// (`Color Color => Color.Red`).
func csharpIsMemberOwnName(n, member *sitter.Node) bool {
	p := n.Parent()
	if p == nil {
		return false
	}
	name := p.ChildByFieldName("name")
	if name == nil || !name.Equal(n) {
		return false
	}
	if p.Equal(member) {
		return true
	}
	if p.Type() != "variable_declarator" {
		return false
	}
	vd := p.Parent()
	return vd != nil && vd.Parent() != nil && vd.Parent().Equal(member)
}

// ownMembers declines shared type IDs (namespace, nesting or arity
// collisions and partial types). A single node cannot identify the
// members visible at each site.
func (r *csharpMemberReceivers) ownMembers(decl *sitter.Node) *csharpOwnMembers {
	if decl == nil {
		return nil
	}
	key := int(decl.StartByte())
	if own, ok := r.decls[key]; ok {
		return own
	}
	var own *csharpOwnMembers
	if nameNode := decl.ChildByFieldName("name"); nameNode != nil &&
		!r.duplicates[r.filePath+"::"+csharpCanonBaseIdent(nameNode.Content(r.src))] {
		own = r.indexOwnMembers(decl)
	}
	r.decls[key] = own
	return own
}

// indexOwnMembers reads one type declaration's own member names, nested
// type names and primary-constructor parameters. An explicit interface
// implementation (`IFoo.Bar`) is not reachable by its simple name and is
// left out.
func (r *csharpMemberReceivers) indexOwnMembers(decl *sitter.Node) *csharpOwnMembers {
	src := r.src
	own := &csharpOwnMembers{members: map[string]string{}, nested: map[string]bool{}}
	// A declared type that names a type parameter of the enclosing types
	// is open. A method's type parameters are not in scope where members
	// are declared, so a method `M<Ctx>` does not make a field's Ctx open.
	open := csharpCanonTypeParamsAt(decl, src)
	key := func(nameNode *sitter.Node) string {
		if nameNode == nil {
			return ""
		}
		return csharpCanonBaseIdent(nameNode.Content(src))
	}
	declare := func(nameNode, typ *sitter.Node) {
		name := key(nameNode)
		if name == "" {
			return
		}
		if _, taken := own.members[name]; taken {
			own.members[name] = ""
			return
		}
		own.members[name] = csharpDeclaredReceiverType(typ, src, r.aliases, open)
	}
	body := decl.ChildByFieldName("body")
	for i, nc := 0, csharpNamedChildCount(body); i < nc; i++ {
		m := body.NamedChild(i)
		if m == nil {
			continue
		}
		switch m.Type() {
		case "field_declaration", "event_field_declaration":
			vd := csharpFirstChildOfType(m, "variable_declaration")
			var typ *sitter.Node
			if vd != nil && m.Type() == "field_declaration" {
				typ = vd.ChildByFieldName("type")
			}
			for j, dc := 0, csharpNamedChildCount(vd); j < dc; j++ {
				if d := vd.NamedChild(j); d != nil && d.Type() == "variable_declarator" {
					declare(d.ChildByFieldName("name"), typ)
				}
			}
		case "property_declaration":
			if csharpFirstChildOfType(m, "explicit_interface_specifier") == nil {
				declare(m.ChildByFieldName("name"), m.ChildByFieldName("type"))
			}
		case "method_declaration", "event_declaration":
			if csharpFirstChildOfType(m, "explicit_interface_specifier") == nil {
				declare(m.ChildByFieldName("name"), nil)
			}
		case "class_declaration", "struct_declaration", "record_declaration",
			"interface_declaration", "enum_declaration", "delegate_declaration":
			if name := key(m.ChildByFieldName("name")); name != "" {
				own.nested[name] = true
			}
		}
	}
	// The parameter list is an unnamed child in this grammar. On a record
	// it declares positional properties; on a class or struct, parameters
	// that are in scope across the whole body.
	parameter := func(nameNode, typ *sitter.Node) {
		switch decl.Type() {
		case "record_declaration":
			declare(nameNode, typ)
		case "class_declaration", "struct_declaration":
			if name := key(nameNode); name != "" {
				if own.primary == nil {
					own.primary = map[string]string{}
				}
				own.primary[name] = csharpDeclaredReceiverType(typ, src, r.aliases, open)
			}
		}
	}
	params := csharpFirstChildOfType(decl, "parameter_list")
	for i, nc := 0, csharpNamedChildCount(params); i < nc; i++ {
		if p := params.NamedChild(i); p != nil && p.Type() == "parameter" {
			parameter(p.ChildByFieldName("name"), p.ChildByFieldName("type"))
		}
	}
	// A `params` parameter is flattened: its type and name hang off the
	// list itself.
	if params != nil {
		if nameNode := params.ChildByFieldName("name"); nameNode != nil {
			parameter(nameNode, params.ChildByFieldName("type"))
		}
	}
	own.primaryOutsideInit = r.primaryVisibleInBody(decl)
	return own
}

// primaryVisibleInBody reports whether no member this file cannot see may
// hide decl's primary-constructor parameters in its method bodies: the
// declaration is not partial and has no base that could bring one. A
// struct's bases are interfaces, which declare nothing a simple name
// reaches before the parameter. For a class one file cannot prove that of
// any base - a name says neither which declaration it denotes nor of what
// kind - so a class qualifies only without a base list.
func (r *csharpMemberReceivers) primaryVisibleInBody(decl *sitter.Node) bool {
	if csharpHasModifier(decl, r.src, "partial") {
		return false
	}
	return decl.Type() == "struct_declaration" || csharpFirstChildOfType(decl, "base_list") == nil
}

// csharpNamedChildCount is NamedChildCount for a node that may be nil.
func csharpNamedChildCount(n *sitter.Node) int {
	if n == nil {
		return 0
	}
	return int(n.NamedChildCount())
}

// csharpDeclaredReceiverType returns the receiver type a declared type
// yields: a simple name, a generic name without its arguments, or a
// nullable form of either. Every other shape declines - a builtin or
// lowercase name, var, dynamic, an array, pointer, tuple or function
// pointer, a qualified or alias-qualified name (its last segment says
// nothing about which type is meant), a using alias, and a type parameter
// in scope at the declaration (open).
func csharpDeclaredReceiverType(typ *sitter.Node, src []byte, aliases, open map[string]bool) string {
	nullable := typ != nil && typ.Type() == "nullable_type"
	if nullable {
		typ = typ.ChildByFieldName("type")
	}
	if typ == nil {
		return ""
	}
	nameNode := typ
	switch typ.Type() {
	case "identifier":
	case "generic_name":
		nameNode = csharpFirstChildOfType(typ, "identifier")
		if nameNode == nil {
			return ""
		}
	default:
		return ""
	}
	name := csharpCanonBaseIdent(nameNode.Content(src))
	if typ.Type() == "generic_name" && name == "Nullable" {
		return ""
	}
	// A lowercase first letter is var, dynamic, a keyword-like builtin or
	// a name no convention calls a type; in any script, not only ASCII.
	if first, _ := utf8.DecodeRuneInString(name); name == "" || aliases[name] || open[name] || unicode.IsLower(first) {
		return ""
	}
	if nullable {
		return name + "?"
	}
	return name
}

// csharpInMemberInitializer reports whether n sits in the initializer
// expression of a field or event field declarator or of a property - the
// expression after `=`, lambdas inside it included. An accessor body, an
// expression body and a method are not initializers.
func csharpInMemberInitializer(n *sitter.Node) bool {
	for child, cur := n, n.Parent(); cur != nil; child, cur = cur, cur.Parent() {
		switch cur.Type() {
		case "variable_declarator":
			vd := cur.Parent()
			if vd == nil || vd.Parent() == nil || (vd.Parent().Type() != "field_declaration" && vd.Parent().Type() != "event_field_declaration") {
				continue // a local's declarator inside a lambda or a method
			}
			// What follows the `=`: a fixed-size buffer's size is no
			// initializer.
			for k := 0; k < int(cur.ChildCount()); k++ {
				switch c := cur.Child(k); {
				case c.Equal(child):
					return false
				case c.Type() == "=":
					return true
				}
			}
			return false
		case "property_declaration":
			// The grammar hangs both `= expr` and `=> expr` off the value
			// field; only the first is an initializer.
			value := cur.ChildByFieldName("value")
			return value != nil && value.Equal(child) && value.Type() != "arrow_expression_clause"
		case "class_declaration", "struct_declaration", "record_declaration", "interface_declaration":
			return false
		}
	}
	return false
}
