package languages

import (
	"bytes"
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Racket. Definitions use `define` (value or function), `struct`,
// `define-struct`, `define-syntax`. Modules are `module name lang ...` (or file-level
// `#lang` declarations, which we skip). Imports use `require` with
// string paths and collection names. Comments and strings are blanked out
// before the source is read, except that a require keeps its paths.
var (
	racketDefineFnRe     = regexp.MustCompile(`\(define\s*[(\[][(\[\s]*([\w:*/+<>?!=.-]+)`)
	racketDefineValRe    = regexp.MustCompile(`\(define\s+([\w:*/+<>?!=.-]+)\s`)
	racketDefineStructRe = regexp.MustCompile(`\((?:define-)?struct\s+\(?([\w:*/+<>?!=.-]+)`)
	racketDefineSyntaxRe = regexp.MustCompile(`\(define-syntax(?:-rule)?\s+\(?([\w:*/+<>?!=.-]+)`)
	racketModuleRe       = regexp.MustCompile(`\(module\s+([\w:*/+<>?!=.-]+)`)
	racketProvideRe      = regexp.MustCompile(`\(provide(?:/contract)?\s`)
	racketRequireRe      = regexp.MustCompile(`\(require\s`)
)

// RacketExtractor extracts Racket source using regex.
type RacketExtractor struct{}

func NewRacketExtractor() *RacketExtractor { return &RacketExtractor{} }

func (e *RacketExtractor) Language() string { return "racket" }
func (e *RacketExtractor) Extensions() []string {
	return []string{".rkt", ".rktl", ".rktd", ".scrbl"}
}

func (e *RacketExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	code := blankRacketText(src, strings.HasSuffix(filePath, ".scrbl"))
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "racket",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" {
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
			Language: "racket",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	for _, m := range racketModuleRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindType, line, lineAt(src, racketFormEnd(code, m[0])))
	}
	provides := racketProvideRe.FindAllIndex(code, -1)
	for _, p := range provides {
		p[1] = racketFormEnd(code, p[0])
	}
	for _, m := range racketDefineStructRe.FindAllSubmatchIndex(code, -1) {
		if slices.ContainsFunc(provides, func(p []int) bool { return m[0] > p[0] && m[0] < p[1] }) {
			continue // (contract-out (struct point ...)) exports a struct
		}
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindType, line, lineAt(src, racketFormEnd(code, m[0])))
	}
	for _, m := range racketDefineSyntaxRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, lineAt(src, racketFormEnd(code, m[0])))
	}
	for _, m := range racketDefineFnRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, lineAt(src, racketFormEnd(code, m[0])))
	}
	for _, m := range racketDefineValRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindVariable, line, lineAt(src, racketFormEnd(code, m[0])))
	}

	for _, m := range racketRequireRe.FindAllIndex(code, -1) {
		for _, req := range racketRequires(src, code, m[1], racketFormEnd(code, m[0])) {
			if req.module == "" {
				continue
			}
			result.Edges = append(result.Edges, &graph.Edge{
				From: fileNode.ID, To: "unresolved::import::" + req.module,
				Kind: graph.EdgeImports, FilePath: filePath, Line: lineAt(src, req.offset),
			})
		}
	}

	return result, nil
}

// blankRacketText replaces the text of comments and strings with spaces, so
// that offsets and line numbers stay as they are. The quotes of a string stay.
// In the prose of a Scribble document a quote may have no partner, so there a
// string has to end on its line.
func blankRacketText(src []byte, prose bool) []byte {
	out := []byte(string(src))
	blank := func(from, to int) {
		for i := from; i < to && i < len(out); i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	var datums []int // behind each `#;`, which comments out the next datum
	for i := 0; i < len(src); i++ {
		switch {
		case bytes.HasPrefix(src[i:], []byte("#;")):
			blank(i, i+2)
			i++
			datums = append(datums, i+1)
		case bytes.HasPrefix(src[i:], []byte("#<<")):
			// A here string ends at a line that holds only the name behind `#<<`.
			nameEnd := lineEndAt(src, i)
			name := bytes.TrimRight(src[i+3:nameEnd], "\r")
			end := nameEnd
			for end < len(src) {
				start := end + 1
				end = lineEndAt(src, start)
				if start <= len(src) && bytes.Equal(bytes.TrimRight(src[start:end], "\r"), name) {
					break
				}
			}
			blank(i, end)
			i = end
		case src[i] == ';':
			end := i
			for end < len(src) && src[end] != '\n' {
				end++
			}
			blank(i, end)
			i = end
		case src[i] == '"':
			end := i + 1
			for end < len(src) && src[end] != '"' {
				if src[end] == '\\' {
					end++
				}
				end++
			}
			if prose && end > lineEndAt(src, i) {
				continue
			}
			blank(i+1, end)
			i = end
		case src[i] == '#' && i+1 < len(src) && src[i+1] == '\\':
			blank(i, i+3) // a character, such as #\( or #\"
			i += 2
		case src[i] == '#' && i+1 < len(src) && src[i+1] == '|':
			end, depth := i+2, 1 // block comments nest
			for end < len(src) && depth > 0 {
				switch pair := string(src[end:min(end+2, len(src))]); pair {
				case "|#":
					depth--
					end += 2
				case "#|":
					depth++
					end += 2
				default:
					end++
				}
			}
			blank(i, end)
			i = end - 1
		}
	}
	for _, start := range datums {
		for start < len(out) && strings.IndexByte(" \t\r\n'`,", out[start]) >= 0 {
			start++
		}
		if start < len(out) && strings.IndexByte("([{", out[start]) >= 0 {
			if end := racketFormEnd(out, start); end > start {
				blank(start, end+1)
			}
		}
	}
	return out
}

// lineEndAt returns the offset of the line break that ends the line at pos, or
// the length of src.
func lineEndAt(src []byte, pos int) int {
	if pos >= len(src) {
		return len(src)
	}
	if n := bytes.IndexByte(src[pos:], '\n'); n >= 0 {
		return pos + n
	}
	return len(src)
}

// racketFormEnd returns the offset of the parenthesis that closes the form
// that opens at start, or start when nothing closes it.
func racketFormEnd(code []byte, start int) int {
	depth := 0
	for i := start; i < len(code); i++ {
		switch code[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return start
}

type racketRequire struct {
	module string
	offset int
}

// racketRequires returns the modules named between start and end, the arguments
// of a require. Forms such as (only-in racket/list first) name a module too. A
// submodule of the file itself gets an empty name.
func racketRequires(src, code []byte, start, end int) []racketRequire {
	var out []racketRequire
	for i := start; i < end; {
		switch c := code[i]; {
		case c == '"':
			to := i + 1
			for to < end && code[to] != '"' {
				to++
			}
			if path := string(src[i+1 : to]); path != "" {
				out = append(out, racketRequire{path, i})
			}
			i = to + 1
		case c == '(' || c == '[':
			to := racketFormEnd(code, i)
			if to == i {
				return out
			}
			out = append(out, racketRequireForm(src, code, i+1, to)...)
			i = to + 1
		case c == '\'':
			// 'name is a submodule of this file.
			out = append(out, racketRequire{"", i})
			i = racketWordEnd(code, i+1, end)
		case strings.IndexByte(" \t\r\n`,)]", c) >= 0:
			i++
		default:
			to := racketWordEnd(code, i, end)
			out = append(out, racketRequire{string(src[i:to]), i})
			i = to
		}
	}
	return out
}

// racketRequireForm reads one form of a require, without its parentheses.
func racketRequireForm(src, code []byte, start, end int) []racketRequire {
	word := racketWordEnd(code, start, end)
	switch string(code[start:word]) {
	case "only-in", "except-in", "rename-in", "file", "lib":
		// The module comes first, then names of it.
		if all := racketRequires(src, code, word, end); len(all) > 0 {
			return all[:1]
		}
	case "prefix-in", "for-meta", "only-meta-in", "relative-in":
		// A prefix, a phase or a base module comes before the modules.
		for word < end && strings.IndexByte(" \t\r\n", code[word]) >= 0 {
			word++
		}
		return racketRequires(src, code, racketWordEnd(code, word, end), end)
	case "for-syntax", "for-template", "for-label", "combine-in":
		return racketRequires(src, code, word, end)
	}
	return nil // (submod "..") and (planet ...) name no file
}

func racketWordEnd(code []byte, start, end int) int {
	for start < end && strings.IndexByte(" \t\r\n()[]\"", code[start]) < 0 {
		start++
	}
	return start
}

var _ parser.Extractor = (*RacketExtractor)(nil)
