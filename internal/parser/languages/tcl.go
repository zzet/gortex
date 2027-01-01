package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Tcl is a command-dispatch language: everything is a command. The
// high-signal forms for extraction are `proc`, `namespace eval`,
// `package require`, and `source`. Namespaces and proc names can be
// qualified with `::`.
//
// The indentation is matched with [ \t], not \s: \s also takes the line breaks
// of blank lines before a declaration, which would move its start line up.
var (
	tclProcRe      = regexp.MustCompile(`(?m)^[ \t]*proc\s+((?:::)?\w+(?:::\w+)*)`)
	tclNamespaceRe = regexp.MustCompile(`(?m)^[ \t]*namespace\s+eval\s+((?:::)?\w+(?:::\w+)*)`)
	// A name does not start with "-", so the -exact option is never taken for it.
	tclPackageRe = regexp.MustCompile(`(?m)^[ \t]*package\s+require\s+(?:-exact[ \t]+)?([\w:.][\w:.-]*)`)
	tclSourceRe  = regexp.MustCompile(`(?m)^[ \t]*source[ \t]+([^\r\n]*)`)
)

// TclExtractor extracts Tcl source using regex.
type TclExtractor struct{}

func NewTclExtractor() *TclExtractor { return &TclExtractor{} }

func (e *TclExtractor) Language() string     { return "tcl" }
func (e *TclExtractor) Extensions() []string { return []string{".tcl", ".tk", ".itcl"} }

func (e *TclExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "tcl",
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
			Language: "tcl",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	for _, m := range tclProcRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, findBlockEnd(lines, line))
	}
	for _, m := range tclNamespaceRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindType, line, findBlockEnd(lines, line))
	}

	for _, m := range tclPackageRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	for _, m := range tclSourceRe.FindAllSubmatchIndex(src, -1) {
		path := tclSourceTarget(string(src[m[2]:m[3]]))
		if path == "" {
			continue
		}
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + path,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// tclSourceTarget returns the file a `source` command names, or "" when the
// name is only known at run time: `source [file join $dir x.tcl]` and
// `source $path` have no path to link. Options and a trailing `;` or comment
// are not part of the path.
func tclSourceTarget(rest string) string {
	word, rest := tclWord(rest)
	if word == "-encoding" {
		_, rest = tclWord(rest)
		word, _ = tclWord(rest)
	}
	if strings.HasPrefix(word, "-") || strings.ContainsAny(word, "$[\\{") {
		return ""
	}
	return word
}

// tclWord splits the first word off a Tcl command line: a "quoted" or {braced}
// word without its delimiters, or a bare word ending at a blank or ';'.
func tclWord(s string) (word, rest string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	closer := ""
	switch s[0] {
	case '"':
		closer = "\""
	case '{':
		closer = "}"
	}
	if closer != "" {
		end := strings.Index(s[1:], closer)
		if end < 0 {
			return "", ""
		}
		return s[1 : 1+end], s[end+2:]
	}
	end := strings.IndexAny(s, " \t;")
	if end < 0 {
		return s, ""
	}
	return s[:end], s[end:]
}

var _ parser.Extractor = (*TclExtractor)(nil)
