package languages

import (
	"bytes"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// goLocalNames knows where the names one Go function declares are in scope:
// its receiver, parameters and named results, and the variables and types of
// its body and of the closures in it. The body is read at the first lookup of a
// name that the text of the function may declare.
type goLocalNames struct {
	decl         *sitter.Node
	src          []byte
	imports      map[string]string
	paramImports map[string]string // of the function itself, by name
	mayDeclare   map[string]bool
	mayHide      map[string]bool
	mayBeParam   map[string]bool
	scopes       map[string][]goNameScope
}

func newGoLocalNames(decl *sitter.Node, src []byte, imports map[string]string) *goLocalNames {
	return &goLocalNames{
		decl: decl, src: src, imports: imports,
		paramImports: extractGoParamImports(decl.ChildByFieldName("parameters"), src, imports),
	}
}

// goNameScope is the byte range in which one declaration of a name applies. A
// parameter also has the import path of its type.
type goNameScope struct {
	from, end  uint32
	importPath string
}

// declared reports whether name, used at byte pos, means something the function
// declares and not the package-level declaration of that name.
func (l *goLocalNames) declared(name string, pos uint32) bool {
	if l == nil || name == "" || !l.mayBeDeclared(name) {
		return false
	}
	l.read()
	for _, s := range l.scopes[name] {
		if s.from <= pos && pos < s.end {
			return true
		}
	}
	return false
}

// paramImport returns the import path of the type of the parameter that name
// means at byte pos, in the function or in a closure of it. It returns "" when
// name is no parameter there or its type is of this package.
func (l *goLocalNames) paramImport(name string, pos uint32) string {
	if l == nil {
		return ""
	}
	own := l.paramImports[name]
	if own == "" && !l.mayBeClosureParam(name) || !l.mayBeHidden(name) {
		return own
	}
	l.read()
	inner := goNameScope{}
	for _, s := range l.scopes[name] {
		if s.from <= pos && pos < s.end && s.from >= inner.from {
			inner = s
		}
	}
	return inner.importPath
}

// mayBeClosureParam reports whether the text of the body has name where a
// parameter of a closure could be.
func (l *goLocalNames) mayBeClosureParam(name string) bool {
	if may, known := l.mayBeParam[name]; known {
		return may
	}
	if l.mayBeParam == nil {
		l.mayBeParam = map[string]bool{}
	}
	may := false
	if body := l.decl.ChildByFieldName("body"); body != nil && name != "" {
		text := l.src[body.StartByte():body.EndByte()]
		at := bytes.Index(text, []byte("func("))
		for at >= 0 && !may {
			i := bytes.Index(text[at:], []byte(name))
			if i < 0 {
				break
			}
			before := bytes.TrimRight(text[:at+i], " \t\n")
			at += i + len(name)
			may = bytes.HasSuffix(before, []byte("func(")) || bytes.HasSuffix(before, []byte(","))
			if after := text[at:]; may && !bytes.HasPrefix(after, []byte(",")) {
				// Neither `f(a, t)` nor `a, err := f()` has a type after the name.
				may = bytes.HasPrefix(after, []byte(" ")) &&
					!bytes.HasPrefix(after, []byte(" =")) && !bytes.HasPrefix(after, []byte(" :="))
			}
		}
	}
	l.mayBeParam[name] = may
	return may
}

// mayBeHidden reports whether the text of the body has a parameter's name where a
// declaration could be. Most parameters are only used, as in `t.Stop()`, `f(t)`
// and `f(t, x)`, and then the scopes need not be read.
func (l *goLocalNames) mayBeHidden(name string) bool {
	if may, known := l.mayHide[name]; known {
		return may
	}
	if l.mayHide == nil {
		l.mayHide = map[string]bool{}
	}
	may := false
	if body := l.decl.ChildByFieldName("body"); body != nil {
		text := l.src[body.StartByte():body.EndByte()]
		for at := 0; !may; {
			i := bytes.Index(text[at:], []byte(name))
			if i < 0 {
				break
			}
			start := at + i
			at = start + len(name)
			if start == 0 || at == len(text) || text[start-1] == '.' || isGoIdentByte(text[start-1]) {
				continue
			}
			switch text[at] {
			case ' ', '\t', '\n', ':':
				may = true
			case ',':
				may = text[start-1] != '(' || bytes.HasSuffix(text[:start], []byte("func("))
			}
		}
	}
	l.mayHide[name] = may
	return may
}

// read fills the scopes.
func (l *goLocalNames) read() {
	if l.scopes == nil {
		l.scopes = map[string][]goNameScope{}
		l.decl.WithScratch(func() { l.function(l.decl) })
	}
}

// mayBeDeclared reports whether the text of the function has name without a
// parenthesis after it. Most builtins and package functions are only called, and
// gofmt puts a space after a declared name. Without gofmt, `var f(int)` is missed
// and a call of f keeps its link to the package function.
func (l *goLocalNames) mayBeDeclared(name string) bool {
	if may, known := l.mayDeclare[name]; known {
		return may
	}
	if l.mayDeclare == nil {
		l.mayDeclare = map[string]bool{}
	}
	may := false
	text := l.src[l.decl.StartByte():l.decl.EndByte()]
	for at := 0; !may; {
		i := bytes.Index(text[at:], []byte(name))
		if i < 0 {
			break
		}
		start := at + i
		at = start + len(name)
		partOfName := start > 0 && (text[start-1] == '.' || isGoIdentByte(text[start-1])) ||
			at < len(text) && isGoIdentByte(text[at])
		may = !partOfName && at < len(text) && text[at] != '('
	}
	l.mayDeclare[name] = may
	return may
}

func (l *goLocalNames) declare(name *sitter.Node, from, end uint32) {
	if name == nil {
		return
	}
	text := name.Content(l.src)
	l.scopes[text] = append(l.scopes[text], goNameScope{from: from, end: end})
}

// declareNames declares the identifiers directly in n, which is a declaration
// or the left side of one.
func (l *goLocalNames) declareNames(n *sitter.Node, from, end uint32) {
	if n == nil {
		return
	}
	for c := range n.NamedChildren() {
		if c.Type() == "identifier" {
			l.declare(c, from, end)
		}
	}
}

// function reads a declared function or a function literal.
func (l *goLocalNames) function(n *sitter.Node) {
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	for _, field := range []string{"receiver", "type_parameters", "parameters", "result"} {
		if list := n.ChildByFieldName(field); list != nil {
			for decl := range list.NamedChildren() {
				l.declareNames(decl, body.StartByte(), body.EndByte())
			}
		}
	}
	for name, path := range extractGoParamImports(n.ChildByFieldName("parameters"), l.src, l.imports) {
		scopes := l.scopes[name]
		scopes[len(scopes)-1].importPath = path
	}
	l.walk(body, body.EndByte())
}

// walk reads n, whose declarations apply up to end unless n opens a scope of
// its own. A variable is in scope after its declaration, a type from its name on.
func (l *goLocalNames) walk(n *sitter.Node, end uint32) {
	switch n.Type() {
	case "func_literal":
		l.function(n)
		return
	case "block", "if_statement", "for_statement", "expression_switch_statement", "select_statement",
		"expression_case", "type_case", "default_case", "communication_case":
		end = n.EndByte()
	case "type_switch_statement":
		end = n.EndByte()
		if value := n.ChildByFieldName("value"); value != nil {
			l.declareNames(n.ChildByFieldName("alias"), value.EndByte(), end)
		}
	case "short_var_declaration":
		l.declareNames(n.ChildByFieldName("left"), n.EndByte(), end)
	case "range_clause", "receive_statement":
		left, right := n.ChildByFieldName("left"), n.ChildByFieldName("right")
		if left != nil && right != nil && bytes.Contains(l.src[left.EndByte():right.StartByte()], []byte(":=")) {
			l.declareNames(left, n.EndByte(), end)
		}
	case "var_spec":
		l.declareNames(n, n.EndByte(), end)
	case "type_spec", "type_alias":
		if name := n.ChildByFieldName("name"); name != nil {
			l.declare(name, name.StartByte(), end)
		}
	case "statement_list", "labeled_statement", "for_clause", "var_declaration", "var_spec_list", "type_declaration":
	default:
		// Any other node holds declarations only inside a function literal.
		if !bytes.Contains(l.src[n.StartByte():n.EndByte()], []byte("func")) {
			return
		}
	}
	for c := range n.NamedChildren() {
		l.walk(c, end)
	}
}
