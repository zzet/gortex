package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// VimScript. Functions use abbreviated forms (`fu`, `func`, `function`),
// may include `!` for override, and scope prefixes like `s:`, `g:`,
// `<SID>`. `let` defines variables; `source` pulls in files; `command`
// defines user commands. A call names a user function when the name has a
// `s:` or `g:` scope, holds a `#`, or starts with a capital letter: the names of
// built-in functions never do.
var (
	vimFunctionRe = regexp.MustCompile(`(?im)^[ \t]*fu(?:n(?:c(?:t(?:i(?:on?)?)?)?)?)?!?\s+(?:s:|g:|b:|l:|<[sS][iI][dD]>)?([\w#.]+)`)
	vimLetRe      = regexp.MustCompile(`(?im)^[ \t]*let\s+(s:|g:|b:|l:|w:|t:)?(\w+)`)
	vimSourceRe   = regexp.MustCompile(`(?im)^[ \t]*so(?:urce|u)?\s+(\S+)`)
	vimCommandRe  = regexp.MustCompile(`(?im)^[ \t]*com(?:m|mand)?!?\s+(?:-\S+\s+)*(\w+)`)
	vimCallRe     = regexp.MustCompile(`([sgSG]:|<[sS][iI][dD]>)?([A-Za-z_][\w#.]*)\(`)
)

// vimFunctionEnds holds `endfunction` and its abbreviations.
var vimFunctionEnds = []string{
	"endfunction", "endfunctio", "endfuncti", "endfunct", "endfunc", "endfun", "endfu", "endf",
}

// VimExtractor extracts VimScript source using regex.
type VimExtractor struct{}

func NewVimExtractor() *VimExtractor { return &VimExtractor{} }

func (e *VimExtractor) Language() string { return "vim" }
func (e *VimExtractor) Extensions() []string {
	return []string{".vim", ".vimrc", ".gvimrc", ".nvim"}
}

func (e *VimExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "vim",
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
			Language: "vim",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	for _, m := range vimFunctionRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, findKeywordBlockEnd(lines, line, vimFunctionEnds...))
	}
	funcRanges := buildFuncRanges(result)
	for _, m := range vimLetRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[4]:m[5]])
		line := lineAt(src, m[0])
		local := m[2] < 0 || strings.EqualFold(string(src[m[2]:m[3]]), "l:")
		if local && findEnclosingFunc(funcRanges, line) != "" {
			continue // a local variable of the function
		}
		add(name, graph.KindVariable, line, line)
	}
	for _, m := range vimCommandRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, line)
	}

	for _, m := range vimSourceRe.FindAllSubmatchIndex(src, -1) {
		path := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + path,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	code := []byte(strings.Join(blankVimText(lines), "\n"))
	lineStarts := lineStartOffsets(code)
	for _, m := range vimCallRe.FindAllSubmatchIndex(code, -1) {
		name := string(code[m[4]:m[5]])
		scoped := m[2] >= 0
		if m[0] > 0 && isVimWordByte(code[m[0]-1]) {
			continue
		}
		if !scoped && m[0] > 0 && strings.IndexByte(":.&", code[m[0]-1]) >= 0 &&
			!bytes.HasSuffix(code[:m[0]], []byte("..")) && !bytes.HasSuffix(code[:m[0]], []byte("&&")) {
			continue // a method or a function reference in a variable, as in l:Done()
		}
		if !scoped && !strings.Contains(name, "#") && (name[0] < 'A' || name[0] > 'Z') {
			continue // a built-in function
		}
		line := lineForOffset(lineStarts, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || callerID == filePath+"::"+name {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

func isVimWordByte(c byte) bool {
	return c == '_' || c == '#' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// blankVimText replaces the strings and comments of each line with spaces. A
// double quote that nothing closes on its line starts a comment.
func blankVimText(lines []string) []string {
	out := make([]string, len(lines))
	for n, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), `"`) {
			continue
		}
		b := []byte(line)
		for i := 0; i < len(b); i++ {
			quote := b[i]
			if quote != '"' && quote != '\'' {
				continue
			}
			end := i + 1
			for end < len(b) && b[end] != quote {
				if quote == '"' && b[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(b) {
				if quote == '\'' {
					continue
				}
				end = len(b) - 1
			}
			for j := i; j <= end; j++ {
				b[j] = ' '
			}
			i = end
		}
		out[n] = string(b)
	}
	return out
}

var _ parser.Extractor = (*VimExtractor)(nil)
