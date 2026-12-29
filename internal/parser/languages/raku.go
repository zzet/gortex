package languages

import (
	"bytes"
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Raku (formerly Perl 6) has first-class OO (`class`, `role`, `grammar`),
// rich dispatch (`multi`, `proto`, `only`), and `sub` / `method` for
// callables. A `unit` form declares the rest of the file. Imports use `use`,
// `need`, or `import`. A call has its parenthesis right behind the name, so
// `if (...)` is none.
//
// The indentation is matched with [ \t], not \s: \s also takes the line breaks
// of blank lines before a declaration, which would move its start line up.
var (
	rakuTypeRe     = regexp.MustCompile(`(?m)^[ \t]*(?:(?:my|our|unit)\s+)*(class|grammar|role|module|package|enum|subset)\s+([A-Za-z_]\w*(?:(?:::|[-'])\w+)*)`)
	rakuCallableRe = regexp.MustCompile(`(?m)^[ \t]*(?:(?:my|our|unit|multi|proto|only)\s+)*(sub|submethod|method|token|rule|regex)\s+[!^]?([A-Za-z_]\w*(?:[-']\w+)*)`)
	rakuMultiRe    = regexp.MustCompile(`(?m)^[ \t]*(?:(?:my|our)\s+)?(?:multi|proto|only)\s+([A-Za-z_]\w*(?:[-']\w+)*)\s*\(`)
	rakuUseRe      = regexp.MustCompile(`(?m)^[ \t]*(?:use|need|import)\s+([A-Za-z_]\w*(?:(?:::|[-'])\w+)*)`)
	rakuVersionRe  = regexp.MustCompile(`^v[0-9]+$`)
	rakuCallRe     = regexp.MustCompile(`([A-Za-z_]\w*(?:[-']\w+)*)\(`)
	rakuHeredocRe  = regexp.MustCompile(`(?:^|[^\w$@%&:.-])(Q|qq?)(?::!?\w+)*?:(?:to|heredoc)(?::!?\w+)*\s*[/<\[({'"]\s*([\w-]+)`)
	rakuCoerceRe   = regexp.MustCompile(`^[A-Z][\w:'-]*\((?:[A-Z][\w:'-]*)?\)`)
)

// RakuExtractor extracts Raku source using regex.
type RakuExtractor struct{}

func NewRakuExtractor() *RakuExtractor { return &RakuExtractor{} }

func (e *RakuExtractor) Language() string { return "raku" }
func (e *RakuExtractor) Extensions() []string {
	return []string{".raku", ".rakumod", ".rakutest", ".p6", ".pm6"}
}

func (e *RakuExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	src = blankRakuText(src)
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "raku",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" {
			return
		}
		// The candidates of a multi and the methods of two classes share a name.
		id, ok := disambiguateID(seen, filePath+"::"+name, start)
		if !ok {
			return
		}
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "raku",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	types := rakuTypeRe.FindAllSubmatchIndex(src, -1)
	for i, m := range types {
		name := string(src[m[4]:m[5]])
		end := rakuDeclEnd(src, m[0], m[5])
		kind := graph.KindType
		switch string(src[m[2]:m[3]]) {
		case "role":
			kind = graph.KindInterface
		case "enum", "subset":
			end = m[5]
		}
		if strings.HasSuffix(strings.Join(strings.Fields(string(src[m[5]:end])), ""), "{...") &&
			slices.ContainsFunc(types[i+1:], func(o []int) bool { return string(src[o[4]:o[5]]) == name }) {
			continue // `class Name { ... }` announces a class that follows
		}
		add(name, kind, lineAt(src, m[0]), lineAt(src, end))
	}

	names := make(map[int]bool) // where a callable is declared, not called
	var patterns [][2]int       // the bodies of tokens, rules and regexes
	for _, m := range rakuCallableRe.FindAllSubmatchIndex(src, -1) {
		end := rakuDeclEnd(src, m[0], m[5])
		kind := graph.KindMethod
		switch string(src[m[2]:m[3]]) {
		case "sub":
			kind = graph.KindFunction
		case "token", "rule", "regex":
			patterns = append(patterns, [2]int{m[0], end})
		}
		names[m[4]] = true
		add(string(src[m[4]:m[5]]), kind, lineAt(src, m[0]), lineAt(src, end))
	}
	for _, m := range rakuMultiRe.FindAllSubmatchIndex(src, -1) {
		names[m[2]] = true
		add(string(src[m[2]:m[3]]), graph.KindFunction, lineAt(src, m[0]), lineAt(src, rakuDeclEnd(src, m[0], m[3])))
	}

	for _, m := range rakuUseRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		if rakuVersionRe.MatchString(mod) {
			continue // `use v6.d;` asks for a version of Raku
		}
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	lineStarts := lineStartOffsets(src)
	for _, m := range rakuCallRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if names[m[2]] || isRakuKeyword(name) || rakuCoerceRe.Match(src[m[2]:]) ||
			slices.ContainsFunc(patterns, func(p [2]int) bool { return m[2] >= p[0] && m[2] < p[1] }) {
			continue
		}
		target := "unresolved::" + name
		if m[2] > 0 {
			var first byte // the one before a prefix of the name
			if m[2] > 1 {
				first = src[m[2]-2]
			}
			switch before := src[m[2]-1]; {
			case before == '.' || before == '?' && first == '.' || before == '!' && (isIdentByteRaku(first) || first == ')'):
				target = "unresolved::*." + name // `$x.name()`, `$x.?name()` or `self!name()`
			case (before == '!' || before == '?') && strings.IndexByte("$@%&:", first) < 0:
				// `!name()` and `?name()` are calls, `$!name()` and `$?name()` are not.
			case before == ':' && first == ':': // `Module::name()`
				if bytes.HasSuffix(src[:m[2]], []byte("nqp::")) {
					continue // an operation of the virtual machine
				}
			case strings.IndexByte("$@%&:<!?^*-'\\", before) >= 0 || before >= '0' && before <= '9':
				continue // a variable, a named argument or a part of a longer name
			}
		}
		line := lineForOffset(lineStarts, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: target,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// rakuDeclEnd returns the offset where the declaration ends that starts at start
// and whose name ends at pos: its closing brace, or a `;` in place of the block.
// `unit class Name;` declares the rest of the file.
func rakuDeclEnd(src []byte, start, pos int) int {
	parens, braces := 0, 0
	for i := pos; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
		case '(', '[':
			if braces == 0 {
				parens++
			}
		case ')', ']':
			if braces == 0 {
				parens--
			}
		case ';':
			if parens <= 0 && braces == 0 {
				if slices.Contains(strings.Fields(string(src[start:pos])), "unit") {
					return len(src)
				}
				return i
			}
		case '{':
			if parens <= 0 {
				braces++
			}
		case '}':
			if parens <= 0 {
				if braces--; braces <= 0 {
					return i
				}
			}
		}
	}
	return pos
}

// blankRakuText replaces POD, comments and the text of strings with spaces, so
// that offsets and line numbers stay as they are.
func blankRakuText(src []byte) []byte {
	out := []byte(string(src))
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	podEnd := ""
	for start := 0; start < len(src); {
		end := start
		for end < len(src) && src[end] != '\n' {
			end++
		}
		text := strings.TrimSpace(string(src[start:end]))
		fields := strings.Fields(text)
		next := end + 1
		switch {
		case podEnd != "":
			// `=begin name` ends at `=end name`, other blocks at an empty line.
			if text == podEnd || podEnd == "\n" && text == "" {
				podEnd = ""
			}
			blank(start, end)
		case len(text) > 1 && text[0] == '=' && text[1] >= 'a' && text[1] <= 'z':
			podEnd = "\n"
			if fields[0] == "=begin" && len(fields) > 1 {
				podEnd = "=end " + fields[1]
			} else if fields[0] == "=finish" {
				next = len(src)
				end = len(src)
			}
			blank(start, end)
		default:
			if stop := blankRakuLine(src, start, end, blank); stop > end {
				next = stop
			}
			// The text of `q:to/END/` starts on the next line.
			for _, m := range rakuHeredocRe.FindAllSubmatchIndex(src[start:end], -1) {
				if out[start+m[2]] == ' ' {
					continue // in a comment or a string
				}
				if stop := rakuHeredocEnd(src, next, string(src[start+m[4]:start+m[5]])); stop > next {
					blank(next, stop)
					next = stop
				}
			}
		}
		start = next
	}
	return out
}

// rakuHeredocEnd returns the offset behind the line that holds only tag, or from
// when there is no such line.
func rakuHeredocEnd(src []byte, from int, tag string) int {
	for pos := from; pos < len(src); {
		end := pos
		for end < len(src) && src[end] != '\n' {
			end++
		}
		if string(bytes.TrimSpace(src[pos:end])) == tag {
			return min(end+1, len(src))
		}
		pos = end + 1
	}
	return from
}

// blankRakuLine blanks the comments and strings between start and end, which
// is the end of the line. It returns where to go on, which is behind end when a
// "#`( ... )" comment takes several lines.
func blankRakuLine(src []byte, start, end int, blank func(from, to int)) int {
	for i := start; i < end; i++ {
		switch c := src[i]; c {
		case '\\':
			i++
		case '#':
			if i+2 < len(src) && src[i+1] == '`' {
				if k := strings.IndexByte("([{<", src[i+2]); k >= 0 {
					depth, j := 0, i+2
					for ; j < len(src); j++ {
						if src[j] == src[i+2] {
							depth++
						} else if src[j] == ")]}>"[k] {
							if depth--; depth == 0 {
								break
							}
						}
					}
					j = min(j+1, len(src))
					blank(i, j)
					for end < j || end < len(src) && src[end] != '\n' {
						end++
					}
					i = j - 1
					continue
				}
			}
			blank(i, end)
			return end + 1
		case '<':
			// A character class such as `<-["{]>`.
			if j := bytes.IndexByte(src[i:end], '['); j == 1 || j == 2 && (src[i+1] == '-' || src[i+1] == '+') {
				if k := bytes.Index(src[i:end], []byte("]>")); k > 0 {
					blank(i, i+k+2)
					i += k + 1
				}
			}
		case '"', '\'':
			if c == '\'' && i > start && isIdentByteRaku(src[i-1]) && i+1 < end && isIdentByteRaku(src[i+1]) {
				continue // a name such as `isn't`
			}
			j := i + 1
			for j < end && src[j] != c {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			if j < end { // a quote without a partner on its line stays as it is
				blank(i+1, j)
				i = j
			}
		}
	}
	return end + 1
}

func isIdentByteRaku(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isRakuKeyword(s string) bool {
	switch s {
	case "if", "elsif", "unless", "while", "until", "for", "given", "when", "with", "without",
		"return", "and", "or", "not", "so", "sub", "method", "submethod", "my", "our", "has", "state", "export":
		return true
	}
	return false
}

var _ parser.Extractor = (*RakuExtractor)(nil)
