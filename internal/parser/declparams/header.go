// Package declparams renders function headers for storage and reads their
// parameters back with the grammar of the declaring language.
package declparams

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Node types whose text is copied as written, whitespace included.
var literalTypes = map[string]bool{
	"string": true, "template_string": true, "regex": true, // JavaScript, TypeScript, Python, Ruby
	"string_array": true, "symbol_array": true, "delimited_symbol": true, // Ruby
	"charlist": true, "sigil": true, "quoted_atom": true, // Elixir
	"quoted_string": true, "character": true, // OCaml
}

// Containers whose members may be separated by a line break alone.
var lineSeparated = map[string]bool{
	"object_type": true, "interface_body": true, "class_body": true, "statement_block": true,
}

// Header returns the source of root between two byte offsets on one line and
// without comments. Members that only a line break separated get a semicolon,
// so the result still parses.
func Header(src []byte, root *sitter.Node, from, to uint32) string {
	if root == nil || from >= to || int(to) > len(src) {
		return ""
	}
	w := headerWriter{src: src, from: from, to: to, pos: from}
	w.node(root)
	return strings.TrimSpace(w.out.String())
}

type headerWriter struct {
	src      []byte
	from, to uint32
	pos      uint32 // end of the source already handled
	space    bool
	last     byte
	out      strings.Builder
}

func (w *headerWriter) node(n *sitter.Node) {
	start, end := n.StartByte(), n.EndByte()
	if start == end || end <= w.from || start >= w.to {
		return
	}
	kind := n.Type()
	if isComment(kind) {
		w.gap(start)
		w.space, w.pos = true, end
		return
	}
	count := int(n.ChildCount())
	if count == 0 || literalTypes[kind] {
		w.gap(start)
		w.text(string(w.src[start:end]))
		w.pos = end
		return
	}
	afterMember := false
	for i := range count {
		child := n.Child(i)
		if lineSeparated[kind] && !isComment(child.Type()) {
			if afterMember && child.IsNamed() {
				w.text(";")
				w.space = true
			}
			afterMember = child.IsNamed()
		}
		w.node(child)
	}
}

// gap handles the source between two tokens. Some grammars leave tokens out
// of the tree, so anything other than whitespace is kept.
func (w *headerWriter) gap(start uint32) {
	if start <= w.pos {
		return
	}
	between := string(w.src[w.pos:start])
	trimmed := strings.TrimSpace(between)
	if trimmed == "" {
		w.space = true
		return
	}
	w.space = w.space || between[0] != trimmed[0]
	w.text(strings.Join(strings.Fields(trimmed), " "))
	w.space = between[len(between)-1] != trimmed[len(trimmed)-1]
}

func (w *headerWriter) text(s string) {
	if w.space && w.out.Len() > 0 && w.last != '(' && w.last != '[' && !strings.ContainsRune(")],;", rune(s[0])) {
		w.out.WriteByte(' ')
	}
	w.space = false
	w.out.WriteString(s)
	w.last = s[len(s)-1]
}

func isComment(kind string) bool {
	return kind == "comment" || kind == "html_comment"
}
