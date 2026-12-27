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
// JSX text, so the parse tree answers. Without a tree from the caller the file
// is parsed here, once, and only when the text allows a comment or a function
// there at all.
type jsSyntax struct {
	filePath string
	text     string
	tree     *parser.ParseTree // the caller's, or nil
	read     bool
	comments []byteSpan   // in source order, never overlapping
	inline   map[int]bool // offsets of the "(" of calls with an inline handler
	markers  *commentMarkers
}

type byteSpan struct{ start, end int }

// newJSSyntax returns nil for other languages; a nil *jsSyntax has no comments
// and no inline handlers.
// tree is used if it is one of the file's language.
func newJSSyntax(filePath, lang, text string, tree *parser.ParseTree) *jsSyntax {
	if lang != "typescript" && lang != "javascript" {
		return nil
	}
	if tree.Tree() == nil || tree.Lang() != "" && tree.Lang() != lang {
		tree = nil
	}
	return &jsSyntax{filePath: filePath, text: text, tree: tree}
}

// inComment reports whether the byte at offset is inside a comment.
func (s *jsSyntax) inComment(offset int) bool {
	if s == nil || !s.read && s.tree == nil && !s.commentPossibleAt(offset) {
		return false
	}
	s.readTree()
	i := sort.Search(len(s.comments), func(i int) bool { return s.comments[i].end > offset })
	return i < len(s.comments) && s.comments[i].start <= offset
}

// commentPossibleAt is false only if no comment can cover offset: there is no
// `//` before it on its line, and the last `/*` before it is closed.
func (s *jsSyntax) commentPossibleAt(offset int) bool {
	if s.markers == nil {
		s.markers = findCommentMarkers(s.text)
	}
	m := s.markers
	if i := sort.SearchInts(m.line, offset); i > 0 && !strings.Contains(s.text[m.line[i-1]:offset], "\n") {
		return true
	}
	i := sort.SearchInts(m.open, offset)
	if i == 0 {
		return false
	}
	closed := sort.SearchInts(m.close, m.open[i-1]+2)
	return closed == len(m.close) || m.close[closed]+2 > offset
}

// commentMarkers has the offsets of every `//`, `/*` and `*/` of a text, so that
// a question about one offset doesn't read the text before it again.
type commentMarkers struct{ line, open, close []int }

func findCommentMarkers(text string) *commentMarkers {
	m := &commentMarkers{}
	for i := 0; i+1 < len(text); i++ {
		switch text[i : i+2] {
		case "//":
			m.line = append(m.line, i)
		case "/*":
			m.open = append(m.open, i)
		case "*/":
			m.close = append(m.close, i)
		}
	}
	return m
}

// hasInlineHandler reports whether the call that starts at offset gets its
// handler written in place, either as the last argument or in a wrapper:
// `app.get('/x', auth, async (c) => {…})`, `app.get('/x', wrap((c) => {…}))`.
// trail is the text of the arguments.
func (s *jsSyntax) hasInlineHandler(offset int, trail string) bool {
	if s == nil || !s.read && s.tree == nil && !strings.Contains(trail, "=>") && !strings.Contains(trail, "function") {
		return false
	}
	open := strings.IndexByte(s.text[offset:], '(')
	if open < 0 {
		return false
	}
	s.readTree()
	return s.inline[offset+open]
}

// jsGrammar is the grammar for a file the caller has no tree of.
func jsGrammar(filePath string) *sitter.Language {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".ts", ".mts", ".cts":
		return typescript.GetLanguage()
	case ".tsx":
		return tsx.GetLanguage()
	}
	return javascript.GetLanguage()
}

func (s *jsSyntax) readTree() {
	if s.read {
		return
	}
	s.read = true
	s.inline = map[int]bool{}
	if s.tree != nil {
		s.walk(s.tree.Tree().RootNode())
		return
	}
	tree, err := parser.ParseFile([]byte(s.text), jsGrammar(s.filePath))
	if err != nil || tree == nil {
		return
	}
	defer tree.Close()
	s.walk(tree.RootNode())
}

func (s *jsSyntax) walk(n *sitter.Node) {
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
		s.walk(child)
	}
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
