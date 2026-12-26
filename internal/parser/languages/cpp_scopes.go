package languages

import (
	"slices"
	"sort"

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
	unclear         bool // where it ends depends on an #if; end is the first possible place
}

// cppScopes holds the scopes of one file in the order in which they open. They
// are read only when the tree has an error in a type.
type cppScopes struct {
	src    []byte
	read   bool
	scopes []cppScope
	// loose are the functions emitAfterBody found that aren't linked to a type.
	loose []*graph.Node
}

// bodyEnd returns the offset of the brace that closes the body of a type, or 0
// if the tree is right about it anyway or the text gives no clear end.
func (s *cppScopes) bodyEnd(typeNode, body *sitter.Node) int {
	if !typeNode.HasError() {
		return 0
	}
	if !s.read {
		s.read = true
		s.scopes = readCppScopes(s.src)
	}
	open := int(body.StartByte())
	i := sort.Search(len(s.scopes), func(i int) bool { return s.scopes[i].open >= open })
	if i == len(s.scopes) || s.scopes[i].open != open || s.scopes[i].unclear {
		return 0
	}
	return s.scopes[i].end
}

// typeAround returns the name of the class, struct or union whose braces hold
// offset at, or "" if at lies in no braces, a namespace or something else.
func (s *cppScopes) typeAround(at int) string {
	i := sort.Search(len(s.scopes), func(i int) bool { return s.scopes[i].open >= at }) - 1
	for i >= 0 && s.scopes[i].end > 0 && s.scopes[i].end < at {
		i = s.scopes[i].parent
	}
	if i < 0 {
		return ""
	}
	return cppTypeOfHead(s.src[s.scopes[i].head:s.scopes[i].open])
}

// readCppScopes pairs the braces outside comments, literals and preprocessor
// lines. The first branch of an #if decides what stays open after it. If the
// branches leave a different number of braces open, or one closes a brace from
// before the #if, the end of the scopes concerned is unclear.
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
	// compare marks what is open before and after two branches that don't leave
	// the same number of braces open.
	compare := func(b *branches, other []int) {
		if len(other) != len(stack) {
			for _, i := range slices.Concat(b.before, other, stack) {
				scopes[i].unclear = true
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
				ifs = append(ifs, branches{before: slices.Clone(stack), scopes: len(scopes)})
			case len(ifs) == 0:
			case name == "endif":
				b := &ifs[len(ifs)-1]
				if b.more {
					compare(b, b.first)
					stack = b.first
				} else {
					compare(b, b.before)
				}
				ifs = ifs[:len(ifs)-1]
			case name == "else" || name == "elif" || name == "elifdef" || name == "elifndef":
				b := &ifs[len(ifs)-1]
				if b.more {
					compare(b, b.first)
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
				scopes = append(scopes, cppScope{head: head, open: i, parent: parent})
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
