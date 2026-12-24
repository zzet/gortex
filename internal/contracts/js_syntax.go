package contracts

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/javascript"
	"github.com/zzet/gortex/internal/parser/tsitter/tsx"
	"github.com/zzet/gortex/internal/parser/tsitter/typescript"
)

// jsSyntax answers what the text of a JavaScript or TypeScript file alone
// cannot: whether a position is in a comment, and whether the last argument of
// a call is a function written in place. The route patterns run over the text
// of the whole file, so an example in a doc comment or a route that was
// commented out matches them too.
//
// `//`, `/*` and `=>` also occur in strings, templates, regular expressions and
// JSX text. So the file is parsed, but only when the text allows a comment or a
// function there at all, and once.
type jsSyntax struct {
	filePath string
	text     string
	parsed   bool
	comments []byteSpan   // in source order, never overlapping
	inline   map[int]bool // offsets of the "(" of calls with an inline handler
}

type byteSpan struct{ start, end int }

// newJSSyntax returns nil for other languages; a nil *jsSyntax has no comments
// and no inline handlers.
func newJSSyntax(filePath, lang, text string) *jsSyntax {
	if lang != "typescript" && lang != "javascript" {
		return nil
	}
	return &jsSyntax{filePath: filePath, text: text}
}

// inComment reports whether the byte at offset is inside a comment.
func (s *jsSyntax) inComment(offset int) bool {
	if s == nil || !s.parsed && !commentPossibleAt(s.text, offset) {
		return false
	}
	s.parse()
	i := sort.Search(len(s.comments), func(i int) bool { return s.comments[i].end > offset })
	return i < len(s.comments) && s.comments[i].start <= offset
}

// commentPossibleAt is false only if no comment can cover offset: there is no
// `//` before it on its line, and the last `/*` before it is closed.
func commentPossibleAt(text string, offset int) bool {
	before := text[:offset]
	if strings.Contains(before[strings.LastIndexByte(before, '\n')+1:], "//") {
		return true
	}
	opened := strings.LastIndex(before, "/*")
	return opened >= 0 && !strings.Contains(before[opened+2:], "*/")
}

// hasInlineHandler reports whether the call that starts at offset gets its
// handler written in place, either as the last argument or in a wrapper:
// `app.get('/x', auth, async (c) => {…})`, `app.get('/x', wrap((c) => {…}))`.
// trail is the text of the arguments.
func (s *jsSyntax) hasInlineHandler(offset int, trail string) bool {
	if s == nil || !strings.Contains(trail, "=>") && !strings.Contains(trail, "function") {
		return false
	}
	open := strings.IndexByte(s.text[offset:], '(')
	if open < 0 {
		return false
	}
	s.parse()
	return s.inline[offset+open]
}

func (s *jsSyntax) parse() {
	if s.parsed {
		return
	}
	s.parsed = true
	grammar := javascript.GetLanguage()
	switch strings.ToLower(filepath.Ext(s.filePath)) {
	case ".ts":
		grammar = typescript.GetLanguage()
	case ".tsx":
		grammar = tsx.GetLanguage()
	}
	tree, err := parser.ParseFile([]byte(s.text), grammar)
	if err != nil || tree == nil {
		return
	}
	defer tree.Close()

	s.inline = map[int]bool{}
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		switch n.Type() {
		case "comment":
			s.comments = append(s.comments, byteSpan{int(n.StartByte()), int(n.EndByte())})
			return
		case "arguments":
			if jsHandlerIsInline(n) {
				s.inline[int(n.StartByte())] = true
			}
		}
		for child := range n.NamedChildren() {
			walk(child)
		}
	}
	walk(tree.RootNode())
}

// jsHandlerIsInline looks at the last argument that can be a handler and
// reports whether it is a function written in place, or a call that wraps one.
func jsHandlerIsInline(args *sitter.Node) bool {
	inline := false
	for arg := range args.NamedChildren() {
		switch arg.Type() {
		case "identifier", "member_expression", "subscript_expression":
			inline = false
		case "arrow_function", "function_expression", "function", "generator_function", "call_expression",
			"parenthesized_expression", "as_expression", "satisfies_expression", "non_null_expression":
			inline = jsHoldsFunction(arg)
		}
	}
	return inline
}

func jsHoldsFunction(n *sitter.Node) bool {
	switch n.Type() {
	case "arrow_function", "function_expression", "function", "generator_function":
		return true
	case "call_expression":
		if n = n.ChildByFieldName("arguments"); n == nil {
			return false
		}
	case "parenthesized_expression", "as_expression", "satisfies_expression", "non_null_expression":
	default:
		return false
	}
	for child := range n.NamedChildren() {
		if jsHoldsFunction(child) {
			return true
		}
	}
	return false
}
