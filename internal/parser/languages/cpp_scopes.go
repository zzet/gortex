package languages

import (
	"bytes"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// A macro the grammar can't read, such as the one before a constructor in
// `FMT_CONSTEXPR size_padding(int n) : size(n) {…}` or the member
// `Q_DISABLE_COPY(Data)` right before the `};`, can make the parser lose a
// closing brace. The type's body then goes on in the tree, up to the end of
// the file at worst, and takes in functions that aren't its members. The
// braces in the text still say where the type ends, and in which type a
// function after it lies.

// cppScope is a pair of braces in the text.
type cppScope struct {
	head, open, end int  // head is where the text before the opening brace starts; end is 0 without a closing one
	parent          int  // index of the scope around it, or -1
	same            int  // its own index, or that of its counterpart in the first branch of an #if, whose end holds for both
	unclear         bool // where it ends depends on an #if; end is the first possible place
}

// maxCppNesting bounds the copies of the open scopes that every #if keeps.
const maxCppNesting = 1000

// cppNamespace is the namespace that a scope opens: a::b, or "" for an anonymous
// one and a scope of another kind.
type cppNamespace struct {
	name   string
	inline bool
}

// cppScopes holds the scopes of one file in the order in which they open. They
// are read only when the tree has an error.
type cppScopes struct {
	src        []byte
	read       bool
	scopes     []cppScope
	namespaces map[int]cppNamespace // what is known of the scopes, by index
	// loose are the functions emitAfterBody found that aren't linked to a type.
	loose []*graph.Node
}

func (s *cppScopes) load() {
	if !s.read {
		s.read = true
		s.scopes = readCppScopes(s.src)
	}
}

// bodyEnd returns the offset of the brace that closes the body of a type, or 0
// if the tree is right about it anyway or the text gives no clear end.
func (s *cppScopes) bodyEnd(typeNode, body *sitter.Node) int {
	if !typeNode.HasError() {
		return 0
	}
	s.load()
	open := int(body.StartByte())
	i := sort.Search(len(s.scopes), func(i int) bool { return s.scopes[i].open >= open })
	if i == len(s.scopes) || s.scopes[i].open != open {
		return 0
	}
	scope := s.scope(i)
	if scope.unclear {
		return 0
	}
	return scope.end
}

// scope returns the scope that decides where the scope with index i ends.
func (s *cppScopes) scope(i int) cppScope {
	for s.scopes[i].same != i {
		i = s.scopes[i].same
	}
	return s.scopes[i]
}

// typeAround returns the name of the class, struct or union whose braces hold
// offset at, or "" if at lies in no braces, a namespace or something else.
func (s *cppScopes) typeAround(at int) string {
	i := sort.Search(len(s.scopes), func(i int) bool { return s.scopes[i].open >= at }) - 1
	for i >= 0 {
		scope := s.scope(i)
		if scope.end == 0 || scope.end > at {
			return cppTypeOfHead(s.src[scope.head:scope.open])
		}
		i = scope.parent
	}
	return ""
}

// namespaceAt returns the namespace around offset at, and the same without the
// inline ones, like enclosingCppNamespace. Both are "" if a brace is missing or
// an #if leaves the end of a namespace unclear, and if s is nil because the tree
// has no error.
func (s *cppScopes) namespaceAt(at int) (full, visible string) {
	if s == nil {
		return "", ""
	}
	s.load()
	var parts, visibleParts []string
	i := sort.Search(len(s.scopes), func(i int) bool { return s.scopes[i].open >= at }) - 1
	for i >= 0 {
		scope, ns := s.scope(i), s.namespace(i)
		if scope.end == 0 || scope.unclear && ns.name != "" {
			return "", ""
		}
		if scope.end > at && ns.name != "" {
			parts = append(parts, ns.name)
			if !ns.inline {
				visibleParts = append(visibleParts, ns.name)
			}
		}
		i = scope.parent
	}
	slices.Reverse(parts)
	slices.Reverse(visibleParts)
	return strings.Join(parts, "::"), strings.Join(visibleParts, "::")
}

// namespace returns the namespace that the scope with index i opens.
func (s *cppScopes) namespace(i int) cppNamespace {
	ns, ok := s.namespaces[i]
	if !ok {
		ns = cppNamespaceOfHead(s.src[s.scopes[i].head:s.scopes[i].open])
		if s.namespaces == nil {
			s.namespaces = make(map[int]cppNamespace)
		}
		s.namespaces[i] = ns
	}
	return ns
}

// readCppScopes pairs the braces outside comments, literals and preprocessor
// lines. The first branch of an #if decides what stays open after it. If the
// branches leave a different number of braces open, or one closes a brace from
// before the #if, the end of the scopes concerned is unclear. Nesting that no
// real file has gives no scopes at all.
func readCppScopes(src []byte) []cppScope {
	type branches struct {
		before, first []int // open scopes before the #if and after its first branch
		scopes        int   // number of scopes that began before the #if
		more          bool  // the first branch is over
	}
	var (
		scopes    []cppScope
		stack     []int
		ifs       []branches
		head      int
		lineStart = true
	)
	// endBranch compares what is open after a branch with the first branch, or
	// with what was open before the #if. Scopes at the same depth share an end;
	// only one that began in a later branch refers to another, which began
	// before it, so following the references ends.
	endBranch := func(b *branches) {
		other := b.before
		if b.more {
			other = b.first
		}
		if len(other) != len(stack) {
			for _, i := range slices.Concat(b.before, other, stack) {
				scopes[i].unclear = true
			}
		} else if b.more {
			for depth, i := range stack {
				if i >= b.scopes {
					scopes[i].same = other[depth]
				}
			}
		}
	}
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			lineStart = true
			i++
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '#' && lineStart:
			end := skipCppDirective(src, i)
			name := cppDirectiveName(src[i+1 : end])
			switch {
			case name == "if" || name == "ifdef" || name == "ifndef":
				if len(stack) > maxCppNesting || len(ifs) > maxCppNesting {
					return nil
				}
				ifs = append(ifs, branches{before: slices.Clone(stack), scopes: len(scopes)})
			case len(ifs) == 0:
			case name == "endif":
				b := &ifs[len(ifs)-1]
				endBranch(b)
				if b.more {
					stack = b.first
				}
				ifs = ifs[:len(ifs)-1]
			case name == "else" || name == "elif" || name == "elifdef" || name == "elifndef":
				b := &ifs[len(ifs)-1]
				if b.more {
					endBranch(b)
				} else {
					b.first, b.more = stack, true
				}
				stack = slices.Clone(b.before)
			}
			i = end
		case c == '/' && i+1 < len(src) && (src[i+1] == '/' || src[i+1] == '*'):
			i = skipCppComment(src, i)
		case c == '"' || c == '\'':
			i = skipCppQuoted(src, i, c)
			lineStart = false
		case isCppIdentByte(c):
			// A number takes its digit separators along: 1'000.
			j := i + 1
			for j < len(src) && (isCppIdentByte(src[j]) || c <= '9' && src[j] == '\'') {
				j++
			}
			if j < len(src) && src[j] == '"' && isCppRawStringPrefix(src[i:j]) {
				j = skipCppRawString(src, j)
			}
			i, lineStart = j, false
		default:
			switch c {
			case '{':
				parent := -1
				if len(stack) > 0 {
					parent = stack[len(stack)-1]
				}
				stack = append(stack, len(scopes))
				scopes = append(scopes, cppScope{head: head, open: i, parent: parent, same: len(scopes)})
			case '}':
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					if scopes[top].end == 0 {
						scopes[top].end = i
					}
					if len(ifs) > 0 && top < ifs[len(ifs)-1].scopes {
						scopes[top].unclear = true
					}
				}
			}
			i++
			if c == '{' || c == '}' || c == ';' {
				head = i
			}
			lineStart = false
		}
	}
	return scopes
}

// cppDirectiveName returns the name of a preprocessor line, given what follows
// its #.
func cppDirectiveName(line []byte) string {
	i := skipCppSpace(line, 0)
	j := i
	for j < len(line) && isCppIdentByte(line[j]) {
		j++
	}
	return string(line[i:j])
}

// cppTypeOfHead returns the name of the class, struct or union that the text
// before an opening brace declares: `template <class T> class EXPORT List
// final : public Base<T>` is List. A function, an enum and a type without a
// name give "".
func cppTypeOfHead(head []byte) string {
	name, isType := "", false
	for i := skipCppSpaceComments(head, 0); i < len(head); i = skipCppSpaceComments(head, i) {
		c := head[i]
		switch {
		case isCppIdentStart(c):
			j := i + 1
			for j < len(head) && isCppIdentByte(head[j]) {
				j++
			}
			switch word := string(head[i:j]); word {
			case "enum":
				return ""
			case "class", "struct", "union":
				name, isType = "", true
			case "final":
			case "const", "noexcept", "override", "volatile", "mutable", "try", "requires":
				if isType {
					return "" // struct Point origin() const
				}
			default:
				if isType {
					name = word // the last one: macros and attributes come first
				}
			}
			i = j
		case c == '<':
			i = skipCppAngles(head, i)
		case c == '(':
			end := matchCppParen(head, i)
			if end < 0 {
				return ""
			}
			// Arguments of a macro or attribute, if the name still follows. In
			// `struct Point origin()` nothing follows.
			i, name = end+1, ""
		case c == ':' && i+1 < len(head) && head[i+1] == ':':
			i += 2
		case c == ':' && isType:
			return name // the bases follow
		case isType && (c == '*' || c == '&' || c == '=' || c == ',' || c == '[' && name != ""):
			return "" // a function or variable of that type
		case c == '#':
			i = skipCppDirective(head, i)
		default:
			i++
		}
	}
	return name
}

// cppNamespaceOfHead reads the namespace that the text before an opening brace
// declares.
func cppNamespaceOfHead(head []byte) cppNamespace {
	inline := false
	for i := skipCppSpaceComments(head, 0); i < len(head); i = skipCppSpaceComments(head, i) {
		c := head[i]
		switch {
		case isCppIdentStart(c):
			j := i + 1
			for j < len(head) && isCppIdentByte(head[j]) {
				j++
			}
			word := string(head[i:j])
			if word == "namespace" {
				return cppNamespace{name: cppNamespaceName(head[j:]), inline: inline}
			}
			i, inline = j, word == "inline"
		case c == '#':
			i = skipCppDirective(head, i)
		case c == '"' || c == '\'':
			i = skipCppQuoted(head, i, c)
		default:
			i++
		}
	}
	return cppNamespace{}
}

// cppNamespaceName returns the name in the text between `namespace` and its {,
// which may also have comments, attributes and macros.
func cppNamespaceName(text []byte) string {
	for i := skipCppSpaceComments(text, 0); i < len(text); i = skipCppSpaceComments(text, i) {
		if !isCppIdentStart(text[i]) {
			end := bytes.Index(text[i:], []byte("]]"))
			if end < 0 {
				return ""
			}
			i += end + 2
			continue
		}
		end := i
		for end < len(text) && (isCppIdentByte(text[end]) || text[end] == ':') {
			end++
		}
		if name := string(text[i:end]); !strings.HasSuffix(name, "inline") { // a::inline b
			return name
		}
		return ""
	}
	return ""
}

// skipCppAngles skips the template parameters or arguments whose < is at i.
func skipCppAngles(src []byte, i int) int {
	depth := 0
	for i < len(src) {
		switch src[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return i + 1
			}
		case '(':
			if end := matchCppParen(src, i); end > 0 {
				i = end
			}
		}
		i++
	}
	return i
}
