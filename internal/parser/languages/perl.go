package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Perl: `sub Name { ... }` for functions, `package Name;` for modules,
// `use Name` / `require Name` for imports. Calls come in many shapes
// (`&name`, `name()`, `Name->method`); we only chase the `name(`
// variety to keep noise down. POD, comment lines, here-documents and the text
// after `__END__` or `__DATA__` hold no code, so they are blanked out first.
var (
	perlSubRe     = regexp.MustCompile(`(?m)^[ \t]*sub\s+(\w+)(\s*(?:\([^)]*\))?\s*;)?`)
	perlPackageRe = regexp.MustCompile(`(?m)^[ \t]*package\s+([\w:]+)[^;{]*([;{])`)
	perlUseRe     = regexp.MustCompile(`(?m)^[ \t]*(?:use|require)\s+([A-Za-z_][\w:]*)`)
	perlVersionRe = regexp.MustCompile(`^v[0-9]+$`)
	perlHeredocRe = regexp.MustCompile(`<<(?:(~?)([A-Za-z_]\w*)|(~?)[ \t]*(?:"([^"\n]+)"|'([^'\n]+)'))`)
	perlCallRe    = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*\(`)
)

// PerlExtractor extracts Perl source using regex.
type PerlExtractor struct{}

func NewPerlExtractor() *PerlExtractor { return &PerlExtractor{} }

func (e *PerlExtractor) Language() string     { return "perl" }
func (e *PerlExtractor) Extensions() []string { return []string{".pl", ".pm", ".t", ".pod"} }

func (e *PerlExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	src = blankPerlText(src)
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "perl",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" || isPerlKeyword(name) {
			return
		}
		id := filePath + "::" + name
		if kind == graph.KindFunction {
			// Packages of one file can each have a sub of the same name.
			var ok bool
			if id, ok = disambiguateID(seen, id, start); !ok {
				return
			}
		} else if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "perl",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	packages := perlPackageRe.FindAllSubmatchIndex(src, -1)
	for i, m := range packages {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := len(lines)
		if src[m[4]] == '{' {
			end = findBlockEnd(lines, line)
		} else if i+1 < len(packages) {
			// The next package statement ends this package.
			end = max(line, lineAt(src, packages[i+1][0])-1)
		}
		add(name, graph.KindType, line, end)
	}
	for _, m := range perlSubRe.FindAllSubmatchIndex(src, -1) {
		if m[4] >= 0 {
			continue // a forward declaration, such as `sub greet;`
		}
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, findBlockEnd(lines, line))
	}

	for _, m := range perlUseRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		if perlVersionRe.MatchString(mod) {
			continue // `use v5.36;` asks for a version of Perl
		}
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	callerNames := make(map[string]string, len(result.Nodes))
	for _, n := range result.Nodes {
		callerNames[n.ID] = n.Name
	}
	for _, m := range perlCallRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		// `for my $item (@list)` and `$obj->$cb(1)` name a variable, no sub.
		if isPerlKeyword(name) || m[2] > 0 && src[m[2]-1] == '$' ||
			isPerlQuoteLike(name) && !perlNamesSub(src, m[2]) {
			continue
		}
		line := lineAt(src, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || callerNames[callerID] == name {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// blankPerlText replaces text that is no code with spaces, so that offsets and
// line numbers stay as they are.
func blankPerlText(src []byte) []byte {
	out := []byte(string(src))
	inPod, ended := false, false
	for start := 0; start < len(out); {
		end := start
		for end < len(out) && out[end] != '\n' {
			end++
		}
		line := strings.TrimRight(string(out[start:end]), " \t\r")
		isPod := len(line) > 1 && line[0] == '=' && (line[1] >= 'a' && line[1] <= 'z' || line[1] >= 'A' && line[1] <= 'Z')
		if isPod {
			inPod = true
		}
		if !inPod && (line == "__END__" || line == "__DATA__") {
			ended = true
		}
		if inPod || ended || strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			for i := start; i < end; i++ {
				if out[i] != '\r' {
					out[i] = ' '
				}
			}
		}
		if isPod && strings.HasPrefix(line, "=cut") {
			inPod = false
		}
		code := out[start:end]
		start = min(end+1, len(out))
		// The text of a here-document starts on the next line.
		if stop := perlHeredocEnd(out, code, start); stop > start {
			for i := start; i < stop; i++ {
				if out[i] != '\n' && out[i] != '\r' {
					out[i] = ' '
				}
			}
			start = stop
		}
	}
	return out
}

// perlHeredocEnd returns the offset behind the here-documents that line opens
// and whose text starts at from. It returns from when there are none, or when
// their closing lines are missing, as after the shift in `1 <<WIDTH`.
func perlHeredocEnd(src, line []byte, from int) int {
	pos := from
	for _, m := range perlHeredocRe.FindAllSubmatch(line, -1) {
		indented := len(m[1]) > 0 || len(m[3]) > 0
		tag := string(m[2]) + string(m[4]) + string(m[5])
		found := false
		for pos < len(src) && !found {
			end := pos
			for end < len(src) && src[end] != '\n' {
				end++
			}
			text := strings.TrimSuffix(string(src[pos:end]), "\r")
			if indented {
				text = strings.TrimLeft(text, " \t")
			}
			found = text == tag
			pos = min(end+1, len(src))
		}
		if !found {
			return from
		}
	}
	return pos
}

// isPerlQuoteLike reports the operators that quote text, as in `qw(a b)` or
// `s(a)(b)`. Followed by a bracket they start a string, not a call.
func isPerlQuoteLike(s string) bool {
	switch s {
	case "q", "qq", "qw", "qr", "qx", "m", "s", "tr", "y":
		return true
	}
	return false
}

// perlNamesSub reports whether the word at pos is the name of a sub: it
// follows `->` (a method), `&` or `::`, where an operator name is no operator.
func perlNamesSub(src []byte, pos int) bool {
	before := bytes.TrimRight(src[:pos], " \t\r\n")
	return bytes.HasSuffix(before, []byte("->")) || (bytes.HasSuffix(before, []byte("&")) && !bytes.HasSuffix(before, []byte("&&"))) || bytes.HasSuffix(before, []byte("::"))
}

func isPerlKeyword(s string) bool {
	switch s {
	case "if", "elsif", "else", "unless", "while", "until", "for", "foreach",
		"do", "last", "next", "redo", "return", "my", "our", "local", "state",
		"sub", "package", "use", "no", "require", "defined", "undef", "and",
		"or", "not", "xor", "eq", "ne", "lt", "gt", "le", "ge", "cmp":
		return true
	}
	return false
}

var _ parser.Extractor = (*PerlExtractor)(nil)
