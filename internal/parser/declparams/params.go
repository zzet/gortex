package declparams

import (
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/elixir"
	"github.com/zzet/gortex/internal/parser/tsitter/javascript"
	"github.com/zzet/gortex/internal/parser/tsitter/ocaml"
	"github.com/zzet/gortex/internal/parser/tsitter/python"
	"github.com/zzet/gortex/internal/parser/tsitter/ruby"
	"github.com/zzet/gortex/internal/parser/tsitter/typescript"
)

// Shape lists the arguments a declaration takes. Params holds the type of
// each, or the parameter as written if it has none. Keys holds the grammar
// tokens of each type, for comparisons that ignore formatting and comments,
// and is empty for a parameter without a type.
type Shape struct {
	Params []string
	Keys   []string
}

// param is one declared argument. A nil node stands for an argument the
// source does not spell out.
type param struct {
	node   *sitter.Node
	typ    *sitter.Node // nil without a type
	prefix string       // the marker of a variadic parameter, kept with its type
}

func newShape(params []param, src []byte) Shape {
	var s Shape
	for _, p := range params {
		text, key := "_", ""
		switch {
		case p.typ != nil:
			var b strings.Builder
			b.WriteString(p.prefix)
			writeTokens(&b, p.typ, src)
			text, key = p.prefix+p.typ.Content(src), b.String()
		case p.node != nil:
			text = p.node.Content(src)
		}
		s.Params = append(s.Params, strings.Join(strings.Fields(text), " "))
		s.Keys = append(s.Keys, key)
	}
	return s
}

type language struct {
	grammar func() *sitter.Language
	// frames complete a header into a source file: the text before it and
	// after it. They are tried in order.
	frames [][2]string
	// containers are the nodes that can hold the declaration. Other nodes
	// are not searched, so a function in a default value is never taken for
	// the declaration itself.
	containers map[string]bool
	// read returns false for a node that declares no function.
	read func(n *sitter.Node, src []byte) ([]param, bool)
}

var scriptFrames = [][2]string{
	{"", " {}"},
	{"", ""},
	{"({", " {}})"},
	{"class _ {", " {}}"},
	{"class _ {", "}"},
}

var typeScript = language{
	typescript.GetLanguage, append(scriptFrames[:len(scriptFrames):len(scriptFrames)], [2]string{"type _ = ", ""}), scriptContainers, readScript,
}

var languages = map[string]language{
	"javascript": {javascript.GetLanguage, scriptFrames, scriptContainers, readScript},
	"typescript": typeScript,
	// The functions of an embedded script are stored with the language of
	// their host file. TypeScript's grammar reads JavaScript headers too.
	"vue": typeScript, "svelte": typeScript, "astro": typeScript,
	"python": {python.GetLanguage, [][2]string{
		{"", ": pass"}, {"", " pass"}, {"", ""}, {"def ", ": pass"}, {"def _", ": pass"},
	}, set("module", "decorated_definition"), readPython},
	"ruby": {ruby.GetLanguage, [][2]string{
		{"", "\nend"}, {"", ""}, {"def ", "\nend"},
	}, set("program"), readRuby},
	"elixir": {elixir.GetLanguage, [][2]string{
		{"", " do\nend"}, {"", ""}, {"def ", " do\nend"},
	}, set("source"), readElixir},
	"ocaml": {ocaml.GetLanguage, [][2]string{
		{"", " = 0"}, {"", " 0"}, {"", " _ -> 0"}, {"", ` = "_"`}, {"", ""},
		{"class _c = object ", " = 0 end"}, {"let ", " = 0"},
	}, set("compilation_unit", "value_definition", "class_definition", "class_binding", "object_expression"), readOCaml},
}

var scriptContainers = set("program", "export_statement", "ambient_declaration",
	"lexical_declaration", "variable_declaration", "variable_declarator",
	"expression_statement", "labeled_statement", "assignment_expression",
	"parenthesized_expression", "as_expression", "satisfies_expression",
	"object", "pair", "class_declaration", "class_body",
	"field_definition", "public_field_definition", "type_alias_declaration")

func set(kinds ...string) map[string]bool {
	m := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		m[k] = true
	}
	return m
}

// Supports reports whether Parse reads headers of the language.
func Supports(lang string) bool {
	_, ok := languages[lang]
	return ok
}

// Count returns how many arguments a declaration in a source file takes, or
// false for a node that declares no function. It counts what Parse lists.
func Count(lang string, decl *sitter.Node, src []byte) (int, bool) {
	l, ok := languages[lang]
	if !ok || decl == nil {
		return 0, false
	}
	params, ok := l.read(decl, src)
	return len(params), ok
}

// Parse returns the arguments of a function header, or false when the text is
// not one complete declaration. A receiver (Python's self and cls, TypeScript's
// this) and a Ruby block are not arguments.
func Parse(lang, header string) (Shape, bool) {
	l, ok := languages[lang]
	header = strings.TrimSpace(header)
	if !ok || header == "" {
		return Shape{}, false
	}
	// `load(a)` may leave out the def, but a bare name says nothing about arity.
	i := strings.IndexAny(header, " (")
	named := i > 0 && header[i] == '('
	for _, frame := range l.frames {
		if frame[0] == "def " && !named {
			continue
		}
		if shape, ok := l.parse([]byte(frame[0] + header + frame[1])); ok {
			return shape, true
		}
	}
	return Shape{}, false
}

func (l *language) parse(src []byte) (Shape, bool) {
	tree, err := parser.ParseFile(src, l.grammar())
	if err != nil {
		return Shape{}, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return Shape{}, false
	}
	var params []param
	found := 0
	var visit func(*sitter.Node)
	visit = func(n *sitter.Node) {
		if p, ok := l.read(n, src); ok {
			params = p
			found++
		} else if l.containers[n.Type()] {
			for child := range n.NamedChildren() {
				visit(child)
			}
		}
	}
	visit(root)
	if found != 1 {
		return Shape{}, false
	}
	return newShape(params, src), true
}

func readScript(n *sitter.Node, _ []byte) ([]param, bool) {
	switch n.Type() {
	case "function_declaration", "generator_function_declaration", "function_signature",
		"function_expression", "generator_function", "arrow_function", "function_type",
		"method_definition", "method_signature", "abstract_method_signature":
	default:
		return nil, false
	}
	if single := n.ChildByFieldName("parameter"); single != nil {
		return []param{{node: single}}, true
	}
	list := n.ChildByFieldName("parameters")
	if list == nil {
		return nil, false
	}
	var params []param
	for p := range list.NamedChildren() {
		if isComment(p.Type()) {
			continue
		}
		pattern := p.ChildByFieldName("pattern")
		if pattern != nil && pattern.Type() == "this" {
			continue
		}
		typ := p.ChildByFieldName("type")
		if typ == nil || typ.NamedChildCount() == 0 {
			params = append(params, param{node: p})
			continue
		}
		prefix := ""
		if pattern != nil && pattern.Type() == "rest_pattern" {
			prefix = "..."
		}
		params = append(params, param{node: p, typ: typ.NamedChild(0), prefix: prefix})
	}
	return params, true
}

func readPython(n *sitter.Node, src []byte) ([]param, bool) {
	if n.Type() != "function_definition" {
		return nil, false
	}
	var params []param
	first := true
	for p := range n.ChildByFieldName("parameters").NamedChildren() {
		switch p.Type() {
		case "comment", "positional_separator", "keyword_separator":
			continue
		}
		name := p
		if p.Type() == "typed_parameter" {
			name = p.NamedChild(0) // `self: Self`
		}
		receiver := first && name.Type() == "identifier" && (name.Content(src) == "self" || name.Content(src) == "cls")
		first = false
		if receiver {
			continue
		}
		text := p.Content(src)
		stars := text[:len(text)-len(strings.TrimLeft(text, "*"))]
		params = append(params, param{node: p, typ: p.ChildByFieldName("type"), prefix: stars})
	}
	return params, true
}

func readRuby(n *sitter.Node, _ []byte) ([]param, bool) {
	if t := n.Type(); t != "method" && t != "singleton_method" {
		return nil, false
	}
	var params []param
	if list := n.ChildByFieldName("parameters"); list != nil {
		for p := range list.NamedChildren() {
			if t := p.Type(); t != "comment" && t != "block_parameter" {
				params = append(params, param{node: p})
			}
		}
	}
	return params, true
}

func readElixir(n *sitter.Node, src []byte) ([]param, bool) {
	target := n.ChildByFieldName("target")
	if n.Type() != "call" || target == nil {
		return nil, false
	}
	switch target.Content(src) {
	case "def", "defp", "defmacro", "defmacrop":
	default:
		return nil, false
	}
	decl := firstNamed(childOfType(n, "arguments"))
	if decl != nil && decl.Type() == "binary_operator" {
		if op := decl.ChildByFieldName("operator"); op == nil || op.Content(src) != "when" {
			return nil, false
		}
		decl = decl.ChildByFieldName("left")
	}
	switch {
	case decl == nil:
		return nil, false
	case decl.Type() == "identifier":
		return nil, true
	case decl.Type() != "call":
		return nil, false
	}
	var params []param
	if args := childOfType(decl, "arguments"); args != nil {
		for p := range args.NamedChildren() {
			if isComment(p.Type()) {
				continue
			}
			if p.Content(src) == "..." {
				return nil, false // stored by older indexes for any arity
			}
			params = append(params, param{node: p})
		}
	}
	return params, true
}

func readOCaml(n *sitter.Node, _ []byte) ([]param, bool) {
	var params []param
	switch n.Type() {
	case "let_binding", "method_definition":
		for fn := n; fn != nil; {
			for p := range fn.NamedChildren() {
				if p.Type() != "parameter" {
					continue
				}
				var typ *sitter.Node
				if pattern := p.ChildByFieldName("pattern"); pattern != nil && pattern.Type() == "typed_pattern" {
					typ = pattern.ChildByFieldName("type")
				}
				params = append(params, param{node: p, typ: typ})
			}
			// `let f a = fun b -> ...` takes two arguments.
			fn = fn.ChildByFieldName("body")
			if fn != nil && fn.Type() == "function_expression" {
				params = append(params, param{})
			}
			if fn != nil && fn.Type() != "fun_expression" {
				fn = nil
			}
		}
		return params, true
	case "external", "value_specification":
		typ := n.ChildByFieldName("type")
		for typ != nil && typ.Type() == "function_type" {
			domain := typ.ChildByFieldName("domain")
			if domain != nil && domain.Type() == "labeled_argument_type" {
				domain = domain.ChildByFieldName("type")
			}
			params = append(params, param{node: domain, typ: domain})
			typ = typ.ChildByFieldName("codomain")
		}
		return params, true
	}
	return nil, false
}

func firstNamed(n *sitter.Node) *sitter.Node {
	if n != nil {
		for child := range n.NamedChildren() {
			if !isComment(child.Type()) {
				return child
			}
		}
	}
	return nil
}

func childOfType(n *sitter.Node, kind string) *sitter.Node {
	for child := range n.NamedChildren() {
		if child.Type() == kind {
			return child
		}
	}
	return nil
}

func writeTokens(b *strings.Builder, n *sitter.Node, src []byte) {
	if isComment(n.Type()) {
		return
	}
	if count := int(n.ChildCount()); count != 0 && !literalTypes[n.Type()] {
		for i := range count {
			writeTokens(b, n.Child(i), src)
		}
		return
	}
	text := n.Content(src)
	if text == ";" || text == "," {
		text = "," // interchangeable between the members of an object type
	}
	b.WriteString(text)
	b.WriteByte(0) // distinguish adjacent tokens from one combined token
}
