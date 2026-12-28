package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// AutoHotkey covers both v1 and v2 source. Functions in v2 look like
// `MyFunc(a, b) { ... }` while v1 accepts the same plus the legacy
// braceless form. Hotkeys `^!c::` and hotstrings `::abbr::expansion`
// are modelled as function-kind nodes so graph queries can reach them
// with `search_symbols`.
var (
	ahkFuncRe       = regexp.MustCompile(`(?m)^[ \t]*(?:static[ \t]+)?([A-Za-z_]\w*)\(`)
	ahkFuncBodyRe   = regexp.MustCompile(`^\s*(\{|=>)`)
	ahkHotkeyRe     = regexp.MustCompile(`(?m)^[ \t]*([~$*!^+#<>& 0-9A-Za-z_]+?)::`)
	ahkHotstringRe  = regexp.MustCompile(`(?m)^[ \t]*:[*?\w \t-]*:([^:\n]+)::`)
	ahkLabelRe      = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z_][\w]*):[ \t\r]*$`)
	ahkClassRe      = regexp.MustCompile(`(?m)^[ \t]*class[ \t]+([A-Za-z_][\w]*)[^{}\n]*\n?\s*\{`)
	ahkIncludeRe    = regexp.MustCompile(`(?mi)^[ \t]*#include(?:again)?(?:[ \t]*,[ \t]*|[ \t]+)(?:\*i[ \t]+)?([^\r\n]+)`)
	ahkCallRe       = regexp.MustCompile(`\b([A-Za-z_][\w]*)\s*\(`)
	ahkSectionEndRe = regexp.MustCompile(`\n[ \t]*\)`)
	ahkReturnRe     = regexp.MustCompile(`(?i)^[ \t]*return\b`)
)

// AutoHotkeyExtractor extracts AutoHotkey source using regex.
type AutoHotkeyExtractor struct{}

func NewAutoHotkeyExtractor() *AutoHotkeyExtractor { return &AutoHotkeyExtractor{} }

func (e *AutoHotkeyExtractor) Language() string     { return "autohotkey" }
func (e *AutoHotkeyExtractor) Extensions() []string { return []string{".ahk", ".ahkl", ".ah2"} }

func (e *AutoHotkeyExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "autohotkey",
	}
	result.Nodes = append(result.Nodes, fileNode)

	raw := src
	src = ahkBlankCommentsAndStrings(src)
	starts := lineStartOffsets(src)
	lineOf := func(off int) int { return lineForOffset(starts, off) }
	seen := make(map[string]bool)

	addSymbol := func(name string, kind graph.NodeKind, start, end int, meta map[string]any) {
		if name == "" || isAHKKeyword(strings.ToLower(name)) {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "autohotkey",
			Meta:     meta,
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	for _, m := range ahkClassRe.FindAllSubmatchIndex(src, -1) {
		addSymbol(string(src[m[2]:m[3]]), graph.KindType, lineOf(m[0]), lineOf(ahkClose(src, m[1]-1)), nil)
	}

	definitions := make(map[int]bool) // offsets of the names, which are no calls
	entries := make(map[int]bool)     // lines where the code of a label or hotkey ends at the latest
	for _, m := range ahkFuncRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		// `if (x) {` has the same shape as a definition.
		if isAHKKeyword(strings.ToLower(name)) {
			continue
		}
		params := ahkClose(src, m[1]-1)
		body := ahkFuncBodyRe.FindSubmatchIndex(src[params:])
		if body == nil {
			continue
		}
		// A `=>` function is one expression. A block ends at its brace.
		end := lineOf(params + body[3])
		if open := params + body[2]; src[open] == '{' {
			end = lineOf(ahkClose(src, open))
		}
		definitions[m[2]] = true
		entries[lineOf(m[0])] = true
		addSymbol(name, graph.KindFunction, lineOf(m[0]), end, nil)
	}
	for _, re := range []*regexp.Regexp{ahkHotkeyRe, ahkHotstringRe, ahkLabelRe} {
		for _, m := range re.FindAllIndex(src, -1) {
			entries[lineOf(m[0])] = true
		}
	}

	for _, m := range ahkHotkeyRe.FindAllSubmatchIndex(src, -1) {
		name := strings.TrimSpace(string(src[m[2]:m[3]]))
		if name == "" || strings.ContainsAny(name, " ") && !strings.HasPrefix(name, "~") {
			// Bare words followed by `::` are usually labels, not hotkeys.
			// Require a modifier or punctuation to classify as hotkey.
			if !strings.ContainsAny(name, "~^!+#<>&*$") {
				continue
			}
		}
		line := lineOf(m[0])
		addSymbol("hotkey:"+name, graph.KindFunction, line, ahkBodyEnd(src, starts, entries, m[1]), map[string]any{"ahk_kind": "hotkey"})
	}

	for _, m := range ahkHotstringRe.FindAllSubmatchIndex(src, -1) {
		name := strings.TrimSpace(string(src[m[2]:m[3]]))
		line := lineOf(m[0])
		addSymbol("hotstring:"+name, graph.KindFunction, line, ahkBodyEnd(src, starts, entries, m[1]), map[string]any{"ahk_kind": "hotstring"})
	}

	for _, m := range ahkLabelRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineOf(m[0])
		addSymbol(name, graph.KindFunction, line, ahkBodyEnd(src, starts, entries, m[1]), map[string]any{"ahk_kind": "label"})
	}

	for _, m := range ahkIncludeRe.FindAllSubmatchIndex(src, -1) {
		// A quoted path is blank in src, so read it from the original text.
		file, _, _ := strings.Cut(string(raw[m[2]:m[3]]), " ;")
		file = strings.Trim(strings.TrimSpace(file), `<>"'`)
		if file == "" {
			continue
		}
		line := lineOf(m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + file,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	for _, m := range ahkCallRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if definitions[m[2]] || isAHKKeyword(strings.ToLower(name)) {
			continue
		}
		line := lineOf(m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || strings.HasSuffix(callerID, "::"+name) {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// ahkClose returns the offset of the bracket that closes the one at open, or
// the end of src when it is missing. src must have no comments and strings.
func ahkClose(src []byte, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(src)
}

// ahkBodyEnd returns the last line of the code that a hotkey, hotstring or
// label runs, given the offset after its colons. The code is the rest of the
// line, a block, or the lines up to `return`. It is the own line only when
// another entry comes first, since the code then runs on into that entry.
func ahkBodyEnd(src []byte, starts []int, entries map[int]bool, after int) int {
	line := lineForOffset(starts, after)
	lineText := func(n int) []byte {
		if n >= len(starts) {
			return src[starts[n-1]:]
		}
		return src[starts[n-1]:starts[n]]
	}
	rest := src[after:]
	if end := bytes.IndexByte(rest, '\n'); end >= 0 {
		rest = rest[:end]
	}
	if rest = bytes.TrimSpace(rest); len(rest) > 0 && rest[0] != '{' {
		return line
	}
	if next := len(src) - len(bytes.TrimLeft(src[after:], " \t\r\n")); next < len(src) && src[next] == '{' {
		return lineForOffset(starts, ahkClose(src, next))
	}
	depth := 0
	for n := line + 1; n <= len(starts) && !entries[n]; n++ {
		text := lineText(n)
		if depth == 0 && ahkReturnRe.Match(text) {
			return n
		}
		depth += bytes.Count(text, []byte("{")) - bytes.Count(text, []byte("}"))
	}
	return line
}

// ahkBlankCommentsAndStrings returns a copy of src in which comments and the
// text of strings are spaces, so offsets and lines stay the same. A comment
// starts with `;` at the start of a line or after a space, or with `/*` at the
// start of a line. A string without an end on its line is kept, because
// unquoted text of version 1 can hold a lone quote. The exception is a string
// that goes on in a continuation section, which is the lines from one that
// starts with `(` up to one that starts with `)`.
func ahkBlankCommentsAndStrings(src []byte) []byte {
	out := bytes.Clone(src)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	block := false
	open := -1 // the quote of a string that has no end on its line
	for start := 0; start < len(out); {
		end := len(out)
		if i := bytes.IndexByte(out[start:], '\n'); i >= 0 {
			end = start + i
		}
		pos := start
		text := bytes.TrimSpace(out[start:end])
		if !block && bytes.HasPrefix(text, []byte("/*")) {
			block = true
		}
		if block {
			switch {
			case bytes.HasPrefix(text, []byte("*/")):
				block = false
				pos = start + bytes.Index(out[start:end], []byte("*/")) + 2
				blank(start, pos)
			default:
				block = !bytes.HasSuffix(text, []byte("*/"))
				blank(start, end)
				pos = end
			}
		}
		if text = bytes.TrimSpace(out[pos:end]); len(text) > 0 {
			if open >= 0 && text[0] == '(' && !bytes.ContainsRune(text, ')') {
				if section := ahkSectionEndRe.FindIndex(out[end:]); section != nil {
					quote := out[open]
					pos = end + section[1]
					blank(open+1, pos)
					if end = len(out); bytes.IndexByte(out[pos:], '\n') >= 0 {
						end = pos + bytes.IndexByte(out[pos:], '\n')
					}
					if last := ahkStringEnd(out[:end], pos-1, quote); last > 0 {
						blank(pos, last)
						pos = last + 1
					}
				}
			}
			open = -1
		}
		for i := pos; i < end; i++ {
			switch out[i] {
			case ';':
				if i == start || out[i-1] == ' ' || out[i-1] == '\t' {
					blank(i, end)
					i = end
				}
			case '"', '\'':
				if out[i] == '\'' && i > start && isIdentByte(out[i-1]) {
					continue // an apostrophe, as in `don't`
				}
				if last := ahkStringEnd(out[:end], i, out[i]); last > 0 {
					blank(i+1, last)
					i = last
				} else {
					open = i
				}
			}
		}
		start = end + 1
	}
	return out
}

// ahkStringEnd returns the offset of the first quote after open, or -1. A
// backtick escapes the next character.
func ahkStringEnd(line []byte, open int, quote byte) int {
	for i := open + 1; i < len(line); i++ {
		switch line[i] {
		case '`':
			i++
		case quote:
			return i
		}
	}
	return -1
}

func isAHKKeyword(s string) bool {
	switch s {
	case "if", "else", "for", "while", "loop", "until", "break", "continue",
		"return", "exit", "global", "local", "static", "throw", "try", "catch",
		"finally", "switch", "case", "default", "class", "this", "true", "false",
		"not", "and", "or":
		return true
	}
	return false
}

var _ parser.Extractor = (*AutoHotkeyExtractor)(nil)
