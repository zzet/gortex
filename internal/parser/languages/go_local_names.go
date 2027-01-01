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
	decl       *sitter.Node
	src        []byte
	mayDeclare map[string]bool
	scopes     map[string][]goNameScope
}

// goNameScope is the byte range in which one declaration of a name applies.
type goNameScope struct{ from, end uint32 }

// declared reports whether name, used at byte pos, means something the function
// declares and not the package-level declaration of that name.
func (l *goLocalNames) declared(name string, pos uint32) bool {
	if l == nil || name == "" || !l.mayBeDeclared(name) {
		return false
	}
	if l.scopes == nil {
		l.scopes = map[string][]goNameScope{}
		l.decl.WithScratch(func() { l.function(l.decl) })
	}
	for _, s := range l.scopes[name] {
		if s.from <= pos && pos < s.end {
			return true
		}
	}
	return false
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
