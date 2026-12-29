package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Assembly covers multiple dialects from one extractor: NASM, MASM,
// GAS / AT&T, WLA-DX, CA65, and ARM UAL. The set of concepts each
// dialect expresses is small enough to share: labels are the unit of
// code, `call` / `jsr` / `bl` / `jmp` / `bsr` are inter-label edges,
// `.global` / `.globl` / `global` declare exports, `.extern` /
// `extern` / `.import` declare imports, and NASM `%include` plus GAS
// `.include` plus WLA-DX `.INCLUDE` carry file dependencies.
//
// Each label is modelled as a function node so the rest of the
// graph-query surface (get_callers, find_usages, etc.) works without
// a dedicated asm-aware query path.
var (
	asmLabelRe = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z_.][\w.$@]*)\s*:(?:$|[^:=])`)
	// NASM/MASM directives start with bare keyword; GAS prefixes with `.`.
	// Both take a list, in which a name can have a type: `extern foo:proc, bar`.
	asmGlobalRe  = regexp.MustCompile(`(?mi)^[ \t]*\.?(?:global|globl|public)[ \t]+(` + asmNameList + `)`)
	asmExternRe  = regexp.MustCompile(`(?mi)^[ \t]*\.?(?:extern|externdef|import)[ \t]+(` + asmNameList + `)`)
	asmIncludeRe = regexp.MustCompile(`(?mi)^[ \t]*(?:%include|\.include|\.INCLUDE)\s+["<]?([^">\n]+?)[">]?\s*$`)
	// Call-like mnemonics across x86 (call), 6502 (jsr), ARM (bl/blx),
	// 68k (bsr/jsr), MIPS (jal/jalr), RISC-V (jal/jalr), SPARC (call).
	// The match stays on one line, so that a blank line or a label above the
	// call doesn't give it its line.
	asmCallRe = regexp.MustCompile(`(?mi)^[ \t]*(?:[\w.$@]+:)?[ \t]*(call|calll|callq|callw|jsr|bl|blx|bsr|jal|jalr|jmp)[ \t]+([A-Za-z_.][\w.$@]*)`)
	// How to reach the target, not a part of its name: `call foo@PLT`.
	asmRelocRe = regexp.MustCompile(`(?i)@(?:plt|gotpcrel|gotpcrelx|got|notoc|local)$`)
)

const (
	asmTypedName = `[A-Za-z_][\w.$@]*(?:[ \t]*:[ \t]*\w+)*`
	asmNameList  = asmTypedName + `(?:[ \t]*,[ \t]*` + asmTypedName + `)*`
)

// AssemblyExtractor extracts common assembly dialects using regex.
type AssemblyExtractor struct{}

func NewAssemblyExtractor() *AssemblyExtractor { return &AssemblyExtractor{} }

func (e *AssemblyExtractor) Language() string { return "assembly" }
func (e *AssemblyExtractor) Extensions() []string {
	return []string{".asm", ".s", ".S", ".nasm", ".masm", ".inc", ".a65"}
}

func (e *AssemblyExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	src = asmMaskBlockComments(src)
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "assembly",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)

	// Labels → functions. Next-label proximity gives a rough end-line.
	var labels []labelHit
	for _, m := range asmLabelRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isAsmDirective(strings.ToLower(name)) {
			continue
		}
		line := lineAt(src, m[0])
		labels = append(labels, labelHit{name: name, line: line})
	}
	for i, lh := range labels {
		endLine := len(lines)
		if i+1 < len(labels) {
			endLine = labels[i+1].line - 1
		}
		id := filePath + "::" + lh.name
		if seen[id] {
			continue
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindFunction, Name: lh.name,
			FilePath: filePath, StartLine: lh.line, EndLine: endLine,
			Language: "assembly",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: lh.line,
		})
	}

	for _, m := range asmGlobalRe.FindAllSubmatchIndex(src, -1) {
		for _, name := range asmNames(src[m[2]:m[3]]) {
			id := filePath + "::" + name
			if n := findNode(result.Nodes, id); n != nil {
				if n.Meta == nil {
					n.Meta = map[string]any{}
				}
				n.Meta["global"] = true
			}
		}
	}

	for _, m := range asmExternRe.FindAllSubmatchIndex(src, -1) {
		line := lineAt(src, m[0])
		for _, name := range asmNames(src[m[2]:m[3]]) {
			result.Edges = append(result.Edges, &graph.Edge{
				From: fileNode.ID, To: "unresolved::" + name,
				Kind: graph.EdgeImports, FilePath: filePath, Line: line,
			})
		}
	}

	for _, m := range asmIncludeRe.FindAllSubmatchIndex(src, -1) {
		file := strings.TrimSpace(string(src[m[2]:m[3]]))
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + file,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	for _, m := range asmCallRe.FindAllSubmatchIndex(src, -1) {
		target := asmRelocRe.ReplaceAllString(string(src[m[4]:m[5]]), "")
		line := lineAt(src, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || strings.HasSuffix(callerID, "::"+target) {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + target,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// asmNames splits a list matched by asmNameList and drops the types.
func asmNames(list []byte) []string {
	names := strings.Split(string(list), ",")
	for i, name := range names {
		name, _, _ = strings.Cut(name, ":")
		names[i] = strings.TrimSpace(name)
	}
	return names
}

// asmStartsHashComment reports whether src[i] is a `#` or `@` that starts a
// line comment.
func asmStartsHashComment(src []byte, i int, lineStart bool) bool {
	if src[i] != '#' && src[i] != '@' {
		return false
	}
	if lineStart {
		return true
	}
	if src[i-1] != ' ' && src[i-1] != '\t' {
		return false
	}
	return src[i] == '@' || i+1 == len(src) || src[i+1] != '-' && (src[i+1] < '0' || src[i+1] > '9')
}

// asmMaskBlockComments returns src with `/* ... */` comments replaced by
// spaces, line breaks kept. Text after `;`, `//`, `#` or `@` is left alone,
// since a `/*` there (as in a path) opens no comment in most dialects. `#`
// and `@` only count at the start of a line or after a space, unlike in
// `foo@PLT`, and `#` not before a digit or `-`, as `#4` is a number.
func asmMaskBlockComments(src []byte) []byte {
	if !bytes.Contains(src, []byte("/*")) {
		return src
	}
	out := append([]byte(nil), src...)
	lineStart := true
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '\n':
			lineStart = true
			continue
		case c == ' ' || c == '\t':
			continue
		case c == ';' || asmStartsHashComment(src, i, lineStart) || bytes.HasPrefix(src[i:], []byte("//")):
			end := bytes.IndexByte(src[i:], '\n')
			if end < 0 {
				return out
			}
			i += end - 1
		case c == '"':
			for i++; i < len(src) && src[i] != '"' && src[i] != '\n'; i++ {
				if src[i] == '\\' && i+1 < len(src) && src[i+1] != '\n' {
					i++
				}
			}
			if i < len(src) && src[i] == '\n' {
				i--
			}
		case bytes.HasPrefix(src[i:], []byte("/*")):
			end := bytes.Index(src[i+2:], []byte("*/"))
			if end < 0 {
				return out
			}
			end += i + 4
			for ; i < end; i++ {
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
			i--
			continue // the comment may have ended on a new line
		}
		lineStart = false
	}
	return out
}

type labelHit struct {
	name string
	line int
}

func findNode(nodes []*graph.Node, id string) *graph.Node {
	for _, n := range nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// isAsmDirective identifies tokens that look like labels but are
// actually segment / section directives masquerading as `name:`
// syntax in some toolchains. False positives here are cheap; the
// directive gets filtered, the label miss is recovered on the next
// pass through the graph.
func isAsmDirective(s string) bool {
	switch s {
	case ".text", ".data", ".bss", ".rodata", ".section", ".global",
		".globl", ".extern", ".include", ".equ", ".org", ".byte",
		".word", ".long", ".quad", ".ascii", ".asciz", ".string",
		"section", "segment", "ends", "end", "proc", "endp":
		return true
	}
	return false
}

var _ parser.Extractor = (*AssemblyExtractor)(nil)
