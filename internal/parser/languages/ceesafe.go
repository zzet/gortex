package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// CeeSafe currently has no tree-sitter grammar in Gortex. This extractor
// provides a useful declaration outline for its brace-delimited source.
var (
	ceeSafeFunctionRe = regexp.MustCompile(`(?m)^\s*(?:(?:public|private|async|extern)\s+)*fn\s+([A-Za-z_]\w*)\s*(?:<[^>\n]+>\s*)?\(`)
	ceeSafeTypeRe     = regexp.MustCompile(`(?m)^\s*(?:(?:public|private)\s+)*(struct|enum|interface)\s+([A-Za-z_]\w*)\b`)
	ceeSafeImplRe     = regexp.MustCompile(`(?m)^\s*impl\s*(?:<[^>\n]+>\s*)?(?:[A-Za-z_]\w*(?:<[^>\n]+>)?\s+for\s+)?([A-Za-z_]\w*)`)
	ceeSafeImportRe   = regexp.MustCompile(`(?m)^\s*import\s+([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*)\s*;`)
)

type CeeSafeExtractor struct{}

func NewCeeSafeExtractor() *CeeSafeExtractor { return &CeeSafeExtractor{} }

func (e *CeeSafeExtractor) Language() string     { return "ceesafe" }
func (e *CeeSafeExtractor) Extensions() []string { return []string{".cee"} }

func (e *CeeSafeExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines), Language: e.Language(),
	})

	seen := make(map[string]bool)
	type scope struct {
		name      string
		startLine int
		endLine   int
	}
	var scopes []scope
	add := func(name string, kind graph.NodeKind, offset int) {
		id := filePath + "::" + name
		if name == "" || seen[id] {
			return
		}
		seen[id] = true
		line := lineAt(src, offset)
		end := line
		if kind == graph.KindFunction || kind == graph.KindType || kind == graph.KindInterface {
			end = findBlockEnd(lines, line)
		}
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name, FilePath: filePath,
			StartLine: line, EndLine: end, Language: e.Language(),
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: line,
		})
	}

	for _, m := range ceeSafeTypeRe.FindAllSubmatchIndex(src, -1) {
		kind := graph.KindType
		if string(src[m[2]:m[3]]) == "interface" {
			kind = graph.KindInterface
		}
		name := string(src[m[4]:m[5]])
		add(name, kind, m[0])
		start := lineAt(src, m[0])
		scopes = append(scopes, scope{name: name, startLine: start, endLine: findBlockEnd(lines, start)})
	}
	for _, m := range ceeSafeImplRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		start := lineAt(src, m[0])
		scopes = append(scopes, scope{name: name, startLine: start, endLine: findBlockEnd(lines, start)})
	}
	for _, m := range ceeSafeFunctionRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		owner := ""
		ownerStart := 0
		for _, s := range scopes {
			if s.startLine <= line && line <= s.endLine && s.startLine > ownerStart {
				owner, ownerStart = s.name, s.startLine
			}
		}
		if owner != "" {
			name = owner + "." + name
		}
		add(name, graph.KindFunction, m[0])
	}
	for _, m := range ceeSafeImportRe.FindAllSubmatchIndex(src, -1) {
		module := string(src[m[2]:m[3]])
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath, To: "unresolved::import::" + module,
			Kind: graph.EdgeImports, FilePath: filePath, Line: lineAt(src, m[0]),
		})
	}
	return result, nil
}

var _ parser.Extractor = (*CeeSafeExtractor)(nil)
