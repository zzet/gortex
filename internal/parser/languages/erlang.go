package languages

import (
	"path"
	"regexp"
	"strings"

	erlang "github.com/gortexhq/tree-sitter-erlang/bindings/go"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Erlang's module attributes, `-module`, `-export`, `-import` and
// `-behaviour`, are read with regexes. Functions, types, records and calls are
// read from the parse tree.
var (
	erlangModuleRe    = regexp.MustCompile(`(?m)^-module\((\w+)\)`)
	erlangExportRe    = regexp.MustCompile(`(?m)^-export\(\[([^\]]+)\]\)`)
	erlangImportRe    = regexp.MustCompile(`(?m)^-import\((\w+),`)
	erlangBehaviourRe = regexp.MustCompile(`(?m)^-behaviou?r\((\w+)\)`)
)

type ErlangExtractor struct {
	lang *sitter.Language
}

func NewErlangExtractor() *ErlangExtractor {
	return &ErlangExtractor{lang: sitter.NewLanguage(erlang.Language())}
}

func (e *ErlangExtractor) Language() string     { return "erlang" }
func (e *ErlangExtractor) Extensions() []string { return []string{".erl", ".hrl"} }

func (e *ErlangExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	tree, err := parser.ParseFile(src, e.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	root := tree.RootNode()

	res := &parser.ExtractionResult{}
	res.Nodes = append(res.Nodes, &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: int(root.EndPoint().Row) + 1,
		Language: "erlang",
	})
	seen := make(map[string]bool)
	extractErlangTree(root, filePath, src, res, seen)

	if m := erlangModuleRe.FindSubmatchIndex(src); m != nil {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		id := filePath + "::" + name
		if !seen[id] {
			seen[id] = true
			res.Nodes = append(res.Nodes, &graph.Node{
				ID: id, Kind: graph.KindPackage, Name: name,
				FilePath: filePath, StartLine: line, EndLine: line,
				Language: "erlang", Meta: map[string]any{"type_flavor": "module"},
			})
			res.Edges = append(res.Edges, &graph.Edge{
				From: filePath, To: id, Kind: graph.EdgeDefines,
				FilePath: filePath, Line: line,
			})
		}
	}

	exported := make(map[string]bool)
	for _, m := range erlangExportRe.FindAllSubmatchIndex(src, -1) {
		list := string(src[m[2]:m[3]])
		for _, entry := range strings.Split(list, ",") {
			parts := strings.SplitN(strings.TrimSpace(entry), "/", 2)
			if parts[0] != "" {
				exported[strings.TrimSpace(parts[0])] = true
			}
		}
	}
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction && exported[n.Name] {
			if n.Meta == nil {
				n.Meta = map[string]any{}
			}
			n.Meta["exported"] = true
		}
	}

	for _, m := range erlangImportRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		res.Edges = append(res.Edges, &graph.Edge{
			From: filePath, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	for _, m := range erlangBehaviourRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		res.Edges = append(res.Edges, &graph.Edge{
			From: filePath, To: "unresolved::" + name,
			Kind: graph.EdgeImplements, FilePath: filePath, Line: line,
		})
	}

	return res, nil
}

// extractErlangTree adds the functions, types, records and calls. A type is
// named without its argument list, so `t(A)` and `t(A, B)` are one type t. A
// function, a type and a record may share a name, so a type has the id `t()`
// and a record `#t`, as Erlang writes them. Every
// call in a function body is an EdgeCalls: `f(X)` calls f and `lists:map(F, L)`
// calls the map of lists, which the edge keeps in Meta["erlang_module"]. A function
// that is a variable is a call nobody can name and gives none. Types and specs hold `integer()` and the like, which are
// no calls, and stand outside a function.
func extractErlangTree(root *sitter.Node, filePath string, src []byte, res *parser.ExtractionResult, seen map[string]bool) {
	declare := func(n *sitter.Node, kind graph.NodeKind, id, name string, meta map[string]any) *graph.Node {
		if seen[id] {
			return nil
		}
		seen[id] = true
		start := int(n.StartPoint().Row) + 1
		node := &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: int(n.EndPoint().Row) + 1,
			Language: "erlang", Meta: meta,
		}
		res.Nodes = append(res.Nodes, node)
		res.Edges = append(res.Edges, &graph.Edge{
			From: filePath, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
		return node
	}

	// The function declared last. Each clause is a fun_decl of its own, so the
	// clauses that follow extend it.
	var last *graph.Node
	var walk func(n *sitter.Node, caller string)
	walk = func(n *sitter.Node, caller string) {
		switch n.Type() {
		case "type_alias", "opaque", "nominal":
			if head := n.ChildByFieldName("name"); head != nil {
				if name := head.ChildByFieldName("name"); name != nil {
					declare(n, graph.KindType, filePath+"::"+name.Content(src)+"()", name.Content(src), nil)
				}
			}
			return
		case "record_decl":
			if name := n.ChildByFieldName("name"); name != nil {
				declare(n, graph.KindType, filePath+"::#"+name.Content(src), name.Content(src), map[string]any{"type_kind": "record"})
			}
			return
		case "fun_decl":
			caller = ""
			for c := range n.NamedChildren() {
				if c.Type() == "function_clause" {
					if name := c.ChildByFieldName("name"); name != nil {
						caller = filePath + "::" + name.Content(src)
						if last != nil && last.ID == caller {
							last.EndLine = int(n.EndPoint().Row) + 1
						} else {
							last = declare(n, graph.KindFunction, caller, name.Content(src), nil)
						}
					}
					break
				}
			}
		case "call":
			if to := erlangCallTarget(n, src); to != "" && caller != "" {
				edge := &graph.Edge{
					From: caller, To: to, Kind: graph.EdgeCalls,
					FilePath: filePath, Line: int(n.StartPoint().Row) + 1,
				}
				if module := erlangCallModule(n, filePath, src); module != "" {
					edge.Meta = map[string]any{"erlang_module": module}
				}
				res.Edges = append(res.Edges, edge)
			}
		}
		for c := range n.NamedChildren() {
			walk(c, caller)
		}
	}
	walk(root, "")
}

// erlangCallTarget returns the unresolved target of a call node, or "" when
// the callee is not a name.
func erlangCallTarget(call *sitter.Node, src []byte) string {
	name := call.ChildByFieldName("expr")
	if name == nil || name.Type() != "atom" {
		return ""
	}
	if p := call.Parent(); p != nil && p.Type() == "remote" {
		return "unresolved::*." + name.Content(src)
	}
	return "unresolved::" + name.Content(src)
}

// erlangCallModule returns the module in front of a call, or "" for a local call.
// ?MODULE in a source file is the module of that file. Any other expression is
// kept as written: it names no module, so the call stays open.
func erlangCallModule(call *sitter.Node, filePath string, src []byte) string {
	p := call.Parent()
	if p == nil || p.Type() != "remote" {
		return ""
	}
	module := p.ChildByFieldName("module")
	if module == nil {
		return ""
	}
	if inner := module.ChildByFieldName("module"); inner != nil {
		module = inner
	}
	text := module.Content(src)
	if module.Type() == "atom" {
		return strings.Trim(text, "'")
	}
	if own, isSource := strings.CutSuffix(path.Base(filePath), ".erl"); isSource && text == "?MODULE" {
		return own
	}
	return text
}

var _ parser.Extractor = (*ErlangExtractor)(nil)
