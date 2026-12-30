package resolver

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A file with several functions of one name: the place of the value decides.
func TestFnValueBindsToTheFunctionItsNameMeans(t *testing.T) {
	const fn, method = graph.KindFunction, graph.KindMethod
	node := func(kind graph.NodeKind, id, name string, start, end int, receiver string) *graph.Node {
		n := &graph.Node{ID: "a::" + id, Kind: kind, Name: name, FilePath: "a", StartLine: start, EndLine: end, Language: "python"}
		if receiver != "" {
			n.Meta = map[string]any{"receiver": receiver}
		}
		return n
	}
	inBlock := func(n *graph.Node, end, loop int) *graph.Node {
		n.Meta = map[string]any{graph.PyBlockEndMeta: end}
		if loop > 0 {
			n.Meta[graph.PyLoopStartMeta] = loop
		}
		return n
	}
	first, second := node(fn, "use.cb", "cb", 21, 22, ""), node(fn, "use.cb_L23", "cb", 23, 24, "")
	later := node(fn, "use.cb_L26", "cb", 26, 27, "")
	prototype := node(fn, "declared", "cb", 1, 1, "")
	prototype.Meta = map[string]any{"prototype": true}
	var many []*graph.Node
	for i := range fnValueMaxSameLevel + 1 {
		many = append(many, node(fn, fmt.Sprint("cb", i), "cb", 1, 1, ""))
	}
	for _, tc := range []struct {
		name     string
		language string
		nodes    []*graph.Node // besides the function `use` on lines 20 to 29, which names cb on line 25
		want     []string
	}{
		{"its own local function", "python", []*graph.Node{node(fn, "other", "other", 1, 9, ""), node(fn, "other.cb", "cb", 2, 3, ""), node(fn, "use.cb", "cb", 21, 22, "")}, []string{"a::use.cb"}},
		{"a local function over one at the top", "python", []*graph.Node{node(fn, "cb", "cb", 1, 2, ""), node(fn, "use.cb", "cb", 21, 22, "")}, []string{"a::use.cb"}},
		{"the innermost one", "python", []*graph.Node{node(fn, "use.cb", "cb", 21, 22, ""), node(fn, "inner", "inner", 23, 28, ""), node(fn, "inner.cb", "cb", 24, 24, "")}, []string{"a::inner.cb"}},
		{"one further out", "python", []*graph.Node{node(fn, "use.cb", "cb", 21, 22, ""), node(fn, "inner", "inner", 26, 28, ""), node(fn, "inner.cb", "cb", 27, 27, "")}, []string{"a::use.cb"}},
		{"the top level", "python", []*graph.Node{node(fn, "other", "other", 1, 9, ""), node(fn, "other.cb", "cb", 2, 3, ""), node(fn, "cb", "cb", 40, 41, "")}, []string{"a::cb"}},
		{"only local to others", "python", []*graph.Node{node(fn, "other", "other", 1, 9, ""), node(fn, "other.cb", "cb", 2, 3, ""), node(fn, "more", "more", 10, 19, ""), node(fn, "more.cb", "cb", 11, 12, "")}, nil},
		{"two on one level", "python", []*graph.Node{node(fn, "cb", "cb", 1, 2, ""), node(fn, "cb_L4", "cb", 4, 5, "")}, []string{"a::cb", "a::cb_L4"}},
		{"the last one before the use", "python", []*graph.Node{first, second, later}, []string{"a::use.cb_L23"}},
		{"both in other languages", "javascript", []*graph.Node{first, second}, []string{"a::use.cb", "a::use.cb_L23"}},
		{"one that a branch may define", "python", []*graph.Node{first, inBlock(node(fn, "use.cb_L23", "cb", 23, 24, ""), 24, 0)}, []string{"a::use.cb", "a::use.cb_L23"}},
		{"one of the same branch", "python", []*graph.Node{first, inBlock(node(fn, "use.cb_L23", "cb", 23, 24, ""), 25, 0)}, []string{"a::use.cb_L23"}},
		{"a later one of the same loop", "python", []*graph.Node{first, inBlock(node(fn, "use.cb_L26", "cb", 26, 27, ""), 27, 24)}, []string{"a::use.cb", "a::use.cb_L26"}},
		{"none before the use", "python", []*graph.Node{later, node(fn, "use.cb_L28", "cb", 28, 28, "")}, []string{"a::use.cb_L26", "a::use.cb_L28"}},
		{"a function inside runs later", "python", []*graph.Node{first, second, node(fn, "inner", "inner", 25, 25, "")}, []string{"a::use.cb", "a::use.cb_L23"}},
		{"too many on one level", "python", many, nil},
		{"a definition over its prototype", "c", []*graph.Node{prototype, node(fn, "cb", "cb", 40, 41, "")}, []string{"a::cb"}},
		{"no method in Python", "python", []*graph.Node{node(method, "T.cb", "cb", 1, 2, "T"), node(method, "T.go", "go", 19, 30, "T"), node(fn, "cb", "cb", 40, 41, "")}, []string{"a::cb"}},
		{"a method of the type in C#", "csharp", []*graph.Node{node(method, "S.cb", "cb", 1, 2, "S"), node(method, "T.go", "go", 19, 30, "T"), node(method, "T.cb", "cb", 40, 41, "T")}, []string{"a::T.cb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reversed := range []bool{false, true} {
				g := graph.New()
				g.AddNode(node(fn, "use", "use", 20, 29, ""))
				for i := range tc.nodes {
					n := *tc.nodes[i]
					if reversed {
						n = *tc.nodes[len(tc.nodes)-1-i]
					}
					n.Language = tc.language
					g.AddNode(&n)
				}
				g.AddEdge(fnValueCandidateEdge("a::use", "cb", "a", 25))
				require.Equal(t, len(tc.want), ResolveFnValueCallbacks(g))
				for _, id := range tc.want {
					edge := boundCallbackEdge(g, "a::use", id)
					require.NotNil(t, edge, id)
					if len(tc.want) > 1 {
						require.Equal(t, len(tc.want), edge.Meta["overload_set"])
					}
				}
			}
		})
	}
}
