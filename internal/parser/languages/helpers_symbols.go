package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// symbolEmitter is local to a single syntax tree. Walkers pass the current
// caller down the tree so nested functions on the same line stay distinct.
type symbolEmitter struct {
	file   *graph.Node
	src    []byte
	result *parser.ExtractionResult
	seen   map[string]bool
	doc    docCommentLang
}

func newSymbolEmitter(path, lang string, src []byte, root *sitter.Node, doc docCommentLang) *symbolEmitter {
	file := &graph.Node{
		ID: path, Kind: graph.KindFile, Name: path, FilePath: path, Language: lang,
		StartLine: 1, EndLine: int(root.EndPoint().Row) + 1,
	}
	result := &parser.ExtractionResult{Nodes: []*graph.Node{file}}
	result.ParseChecked, result.ParseErrors = parser.ParseErrorVerdict(root)
	return &symbolEmitter{
		file: file, src: src, seen: make(map[string]bool), doc: doc,
		result: result,
	}
}

func (s *symbolEmitter) edge(from, to string, kind graph.EdgeKind, line int) *graph.Edge {
	edge := &graph.Edge{From: from, To: to, Kind: kind, FilePath: s.file.ID, Line: line}
	s.result.Edges = append(s.result.Edges, edge)
	return edge
}

func (s *symbolEmitter) define(decl *sitter.Node, kind graph.NodeKind, receiver, name string) *graph.Node {
	if name == "" {
		return nil
	}
	qual := name
	if receiver != "" {
		qual = receiver + "." + name
	}
	start, end := decl.StartPoint(), decl.EndPoint()
	line := int(start.Row) + 1
	id, ok := disambiguateIDAt(s.seen, s.file.ID+"::"+qual, line, int(start.Column))
	if !ok {
		return nil
	}
	node := &graph.Node{
		ID: id, Kind: kind, Name: name, QualName: qual, FilePath: s.file.ID, Language: s.file.Language,
		StartLine: line, StartColumn: int(start.Column), EndLine: int(end.Row) + 1, EndColumn: int(end.Column),
		Meta: make(map[string]any),
	}
	if doc := ExtractDocAboveByte(s.src, int(decl.StartByte()), s.doc); doc != "" {
		node.Meta["doc"] = doc
	}
	s.result.Nodes = append(s.result.Nodes, node)
	s.edge(s.file.ID, id, graph.EdgeDefines, line)
	if receiver != "" {
		node.Meta["receiver"] = receiver
		s.edge(id, s.file.ID+"::"+receiver, graph.EdgeMemberOf, line)
	}
	return node
}

// signature records the declaration header without the function body or
// arbitrary amounts of source on a malformed declaration.
func (s *symbolEmitter) signature(node *graph.Node, decl, body *sitter.Node) {
	end := decl.EndByte()
	if body != nil {
		end = body.StartByte()
	}
	if start := decl.StartByte(); end > start && end-start <= 1024 {
		node.Meta["signature"] = strings.TrimSpace(string(s.src[start:end]))
	}
}

func (s *symbolEmitter) call(caller, receiver, name string, line int) {
	if name == "" {
		return
	}
	if receiver == "" {
		s.edge(caller, "unresolved::"+name, graph.EdgeCalls, line)
		return
	}
	edge := s.edge(caller, "unresolved::*."+name, graph.EdgeCalls, line)
	edge.Meta = map[string]any{"receiver": receiver}
}
