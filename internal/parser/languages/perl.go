package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Perl: `sub Name { ... }` for functions, `package Name;` for modules,
// `use Name` / `require Name` for imports. Calls come in many shapes
// (`&name`, `name()`, `Name->method`); we only chase the `name(`
// variety to keep noise down. POD, comment lines and the text after
// `__END__` or `__DATA__` hold no code, so they are blanked out first.
var (
	perlSubRe     = regexp.MustCompile(`(?m)^[ \t]*sub\s+(\w+)(\s*(?:\([^)]*\))?\s*;)?`)
	perlPackageRe = regexp.MustCompile(`(?m)^[ \t]*package\s+([\w:]+)[^;{]*([;{])`)
	perlUseRe     = regexp.MustCompile(`(?m)^[ \t]*(?:use|require)\s+([A-Za-z_][\w:]*)`)
	perlVersionRe = regexp.MustCompile(`^v[0-9]+$`)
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
	for _, m := range perlCallRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isPerlKeyword(name) {
			continue
		}
		line := lineAt(src, m[0])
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
		start = end + 1
	}
	return out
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
