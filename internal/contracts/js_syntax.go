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
// cannot: whether a position is in a comment. The route patterns run over the
// text of the whole file, so an example in a doc comment or a route that was
// commented out matches them too.
//
// `//` and `/*` also occur in strings, templates, regular expressions and JSX
// text. So the file is parsed, but only when the text allows a comment there at
// all, and once.
type jsSyntax struct {
	filePath string
	text     string
	parsed   bool
	comments []byteSpan // in source order, never overlapping
}

type byteSpan struct{ start, end int }

// newJSSyntax returns nil for other languages; a nil *jsSyntax has no comments.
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

	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		if n.Type() == "comment" {
			s.comments = append(s.comments, byteSpan{int(n.StartByte()), int(n.EndByte())})
			return
		}
		for child := range n.NamedChildren() {
			walk(child)
		}
	}
	walk(tree.RootNode())
}
