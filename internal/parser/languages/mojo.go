package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Mojo is Python-flavored with Rust-like `fn` and `struct`. Bodies
// are indent-delimited. We capture `fn`/`def` functions, `struct`
// and `trait` types, plus `from ... import ...` and `import ...`.
var (
	mojoFuncRe   = regexp.MustCompile(`(?m)^[ \t]*(?:async\s+)?(?:fn|def)\s+(\w+)\s*[\[(]`)
	mojoTypeRe   = regexp.MustCompile(`(?m)^[ \t]*(?:struct|trait)\s+(\w+)`)
	mojoFromRe   = regexp.MustCompile(`(?m)^[ \t]*from\s+([\w.]+)\s+import\s+`)
	mojoImportRe = regexp.MustCompile(`(?m)^[ \t]*import\s+([\w.]+)`)
	mojoCallRe   = regexp.MustCompile(`\b([a-zA-Z_]\w*)\s*\(`)
)

// MojoExtractor extracts Mojo source using regex.
type MojoExtractor struct{}

func NewMojoExtractor() *MojoExtractor { return &MojoExtractor{} }

func (e *MojoExtractor) Language() string     { return "mojo" }
func (e *MojoExtractor) Extensions() []string { return []string{".mojo", ".🔥"} }

func (e *MojoExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	// Docstrings, strings and comments hold no code, and a docstring at a lower
	// indent does not end a block. Mojo writes them as GDScript does.
	src = gdMaskLiterals(src)
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "mojo",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" || isMojoKeyword(name) {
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
			Language: "mojo",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	// A node stands for every function of its name in the file: the lines of the
	// others stay in the metadata for buildFuncRanges. A function inside another
	// one is not visible outside of it, so a node is local if all of them are.
	outerEnd := 0
	ranges := make(map[string][]funcRange)
	visible := make(map[string]bool)
	for _, m := range mojoFuncRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := mojoFuncEnd(lines, line, lineAt(src, mojoSignatureEnd(src, m[1]-1)))
		add(name, graph.KindFunction, line, end)
		ranges[name] = append(ranges[name], funcRange{startLine: line, endLine: end})
		if line > outerEnd {
			visible[name] = true
			outerEnd = end
		}
	}
	for _, n := range result.Nodes {
		if n.Kind != graph.KindFunction {
			continue
		}
		n.Meta = map[string]any{}
		if !visible[n.Name] {
			n.Meta["local"] = true
		}
		if others := ranges[n.Name][1:]; len(others) > 0 {
			overloads := make([]map[string]any, 0, len(others))
			for _, o := range others {
				overloads = append(overloads, map[string]any{"line": o.startLine, "end_line": o.endLine})
			}
			n.Meta[metaOverloadRanges] = overloads
		}
	}
	for _, m := range mojoTypeRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindType, line, findIndentedBlockEnd(lines, line))
	}

	for _, m := range mojoFromRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	for _, m := range mojoImportRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	for _, m := range mojoCallRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isMojoKeyword(name) {
			continue
		}
		line := lineAt(src, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || strings.HasSuffix(callerID, "::"+name) {
			continue
		}
		edge := &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		}
		if receiver := mojoReceiver(src, m[2]); receiver != "" {
			edge.Meta = map[string]any{"receiver_type": receiver}
		}
		result.Edges = append(result.Edges, edge)
	}

	return result, nil
}

// mojoFuncEnd returns the last line of the function declared on line start. Its
// body follows the signature, which ends on line signature: any line up to there
// can have the indent of the function or less.
func mojoFuncEnd(lines []string, start, signature int) int {
	end := signature
	for i := signature; i < len(lines); i++ {
		if trimmed(lines[i]) == "" {
			continue
		}
		if leadingIndent(lines[i]) <= leadingIndent(lines[start-1]) {
			break
		}
		end = i + 1
	}
	return end
}

// mojoSignatureEnd returns the offset of the `:` that ends the signature of a
// function, after its arguments, its result and its `where` clause. open is the
// offset of the `[` or `(` after its name. An unfinished signature ends at the
// `)` of its arguments, or at open without one.
func mojoSignatureEnd(src []byte, open int) int {
	depth, end := 0, open
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '[', '(', '{':
			depth++
		case ']', ')', '}':
			depth--
			if depth <= 0 && src[i] == ')' && end == open {
				end = i
			}
		case ':':
			if depth <= 0 {
				return i
			}
		case '\n':
			if depth <= 0 && end != open {
				return end
			}
		}
	}
	return end
}

// mojoReceiver returns the name before the dot of a call, without its
// parameters: `FPUtils` for `FPUtils[x.dtype].exponent_width()`. at is the
// offset of the called name. The receiver may be a value and not a type; the
// resolver uses it only where a type has that name.
func mojoReceiver(src []byte, at int) string {
	if at == 0 || src[at-1] != '.' {
		return ""
	}
	end := at - 1
	if end > 0 && src[end-1] == ']' {
		depth := 0
		for end > 0 {
			end--
			if src[end] == ']' {
				depth++
			} else if src[end] == '[' {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if depth != 0 {
			return ""
		}
	}
	start := end
	for start > 0 && (src[start-1] == '_' || src[start-1] >= '0' && src[start-1] <= '9' ||
		src[start-1] >= 'A' && src[start-1] <= 'Z' || src[start-1] >= 'a' && src[start-1] <= 'z') {
		start--
	}
	if name := string(src[start:end]); !isMojoKeyword(name) {
		return name
	}
	return ""
}

func isMojoKeyword(s string) bool {
	switch s {
	case "if", "elif", "else", "while", "for", "in", "not", "and", "or",
		"fn", "def", "struct", "trait", "alias", "var", "let",
		"return", "yield", "raise", "try", "except", "finally",
		"import", "from", "as", "with", "pass", "break", "continue",
		"True", "False", "None", "self", "async", "await", "owned",
		"borrowed", "inout", "mut", "ref":
		return true
	}
	return false
}

var _ parser.Extractor = (*MojoExtractor)(nil)
